package usecase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

const testExpiryRetry = 15 * time.Second

type testExpiry struct {
	slot     domain.TestSlot
	retryAt  time.Time
	reported bool
}

func (t *PRTest) lockTest(ctx context.Context) (func(), error) {
	select {
	case t.lifecycle <- struct{}{}:
		return func() { <-t.lifecycle }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("cannot enter the test lifecycle: %w", ctx.Err())
	}
}

func (t *PRTest) testChanged() {
	select {
	case t.changed <- struct{}{}:
	default:
	}
}

func (t *PRTest) stopSlot(ctx context.Context, slot domain.TestSlot, reason domain.TestAttemptState) (bool, error) {
	select {
	case t.commands <- struct{}{}:
		defer func() { <-t.commands }()
	case <-ctx.Done():
		return false, fmt.Errorf("cannot enter the test stop lifecycle: %w", ctx.Err())
	}
	current, held, err := t.d.Slots.Current()
	if err != nil {
		return false, fmt.Errorf("cannot recheck the test slot before stopping: %w", err)
	}
	if !held || !current.SameTest(slot) || !current.At.Equal(slot.At) || current.AttemptID != slot.AttemptID || current.AttemptID != "" && current.CardChannel != slot.CardChannel {
		return false, nil
	}
	if slot.Stop == "" {
		return false, errors.New("the test slot has no stop recipe; retain its reservation until the recipe is repaired")
	}
	if slot.Expired(t.d.Now()) { reason = domain.TestAttemptExpired }
	var recordErr error
	if slot.AttemptID != "" {
		if attempts, ok := t.d.Slots.(ITestAttempts); ok {
			recordSlot := slot
			if reason == domain.TestAttemptExpired {
				if original, found, err := attempts.Attempt(slot); err == nil && found && original.Slot.AttemptID == slot.AttemptID {
					recordSlot = original.Slot
				}
			}
			recordErr = attempts.SetAttemptState(recordSlot, reason)
		} else { recordErr = errors.New("bound owner-test attempt store is unavailable") }
		if recordErr != nil && reason != domain.TestAttemptExpired {
			return false, fmt.Errorf("cannot persist the owner-test terminal reason; retain its guarded slot: %w", recordErr)
		}
	}
	if err := t.d.Shell.RunIn(ctx, slot.Dir, fmt.Sprintf("%s.log", slot.Dir), slot.Stop); err != nil {
		return false, fmt.Errorf("cannot stop the test of %s: %w", slot.Label(), err)
	}
	if recordErr != nil { return false, fmt.Errorf("expired app stopped but terminal state is not durable; retain its guarded slot: %w", recordErr) }
	if err := t.d.Slots.Release(slot.Workspace, slot.IssueKey, slot.Repo); err != nil {
		return false, fmt.Errorf("cannot free the stopped test slot of %s: %w", slot.Label(), err)
	}
	t.testChanged()
	return true, nil
}

func (t *PRTest) RunExpiry(ctx context.Context) error {
	for {
		select {
		case <-t.changed:
		default:
		}
		delay, err := t.CheckExpiry(ctx)
		if err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("cannot expire the owner's test")
		}
		alarm, stop := t.d.Timer(delay)
		select {
		case <-ctx.Done():
			stop()
			return fmt.Errorf("test expiry watch ended: %w", ctx.Err())
		case <-t.changed:
		case <-alarm:
		}
		stop()
	}
}

func (t *PRTest) CheckExpiry(ctx context.Context) (time.Duration, error) {
	t.expiryMu.Lock()
	defer t.expiryMu.Unlock()
	slot, held, err := t.d.Slots.Current()
	if err != nil {
		return testExpiryRetry, fmt.Errorf("cannot read the expiring test slot: %w", err)
	}
	if !held || slot.Workspace != t.d.Workspace {
		t.expiry = testExpiry{}
		return time.Minute, nil
	}
	now := t.d.Now()
	if !slot.Expired(now) {
		if !t.expiry.slot.SameTest(slot) || !t.expiry.slot.At.Equal(slot.At) {
			log.Info().Ctx(ctx).Msgf("test expiry armed for %s: deadline %s, original start %s, maximum lifetime one hour", slot.Label(), slot.ExpiresAt().UTC().Format(time.RFC3339), slot.At.UTC().Format(time.RFC3339))
		}
		t.expiry = testExpiry{slot: slot}
		return slot.ExpiresAt().Sub(now), nil
	}
	if !t.expiry.slot.SameTest(slot) || !t.expiry.slot.At.Equal(slot.At) {
		t.expiry = testExpiry{slot: slot}
	}
	if now.Before(t.expiry.retryAt) {
		return t.expiry.retryAt.Sub(now), nil
	}
	t.expiry.retryAt = now.Add(testExpiryRetry)
	stopCtx, cancel := context.WithTimeout(ctx, t.d.StopTimeout)
	defer cancel()
	unlock, err := t.lockTest(stopCtx)
	if err == nil {
		defer unlock()
		current, ok, readErr := t.d.Slots.Current()
		if readErr != nil {
			err = fmt.Errorf("cannot recheck the expired test: %w", readErr)
		} else if !ok || current.Workspace != t.d.Workspace || !current.SameTest(slot) || !current.At.Equal(slot.At) {
			return time.Minute, nil
		} else {
			_, err = t.closeSlot(stopCtx, current, current.CardChannel)
		}
	}
	if err != nil {
		key := testKey(slot.IssueKey, slot.Repo)
		if slot.IssueKey == "" {
			key = mainTestKey(slot.ThreadTS, slot.Repo)
		}
		t.setState(key, TestState{Phase: TestFailed, Detail: "the test expired, but its stop failed; the device reservation remains"})
		t.expiryFault(ctx, slot)
		return testExpiryRetry, fmt.Errorf("expired test %s still holds its slot after a failed stop: %w", slot.Label(), err)
	}
	log.Info().Ctx(ctx).Msgf("expired the test of %s: maximum lifetime one hour or invalid original start %s", slot.Label(), slot.At.UTC().Format(time.RFC3339))
	t.expiry = testExpiry{}
	return time.Minute, nil
}

func (t *PRTest) expiryFault(ctx context.Context, slot domain.TestSlot) {
	if t.expiry.reported || t.d.Control == nil || ctx.Err() != nil {
		return
	}
	faultCtx, cancel := context.WithTimeout(ctx, min(t.d.StopTimeout, 5*time.Second))
	defer cancel()
	project := ""
	line := fmt.Sprintf("autopilot test expiry fault %s: its one-hour lifetime ended, but its guarded stop failed. Its slot and restart protection remain. Repair the stop recipe; automatic retries continue without owner approval. Original start: %s", slot.Repo, slot.At.UTC().Format(time.RFC3339))
	if slot.IssueKey != "" {
		line = fmt.Sprintf("autopilot fault %s: test expiry stop failed after one hour; its slot and restart protection remain. Repair the stop recipe; automatic retries continue without owner approval.", slot.IssueKey)
		if run, err := t.d.Runs.FindByKey(faultCtx, slot.IssueKey); err == nil {
			project = run.Product
		} else {
			log.Warn().Ctx(faultCtx).Err(err).Msg("cannot find the project of the expired test fault")
		}
	} else {
		for _, configured := range t.d.Registry.Projects {
			if configured.HasRepo(slot.Repo) {
				project = configured.SlackChannel
				break
			}
		}
	}
	if err := t.d.Control.Send(faultCtx, project, line); err != nil {
		log.Error().Ctx(faultCtx).Err(err).Msg("cannot queue the test expiry fault")
		return
	}
	t.expiry.reported = true
}
