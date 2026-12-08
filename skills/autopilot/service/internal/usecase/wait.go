package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
)

const (
	waitCanceledNote = "%s does not start: its blocker %s was canceled. Send `start %s` when it should run."
	waitStartFailed  = "%s could not start after its blockers were done: %s. Send `start %s` to try again."
)

// IWaitLinear reads a waiting issue and its blockers.
type IWaitLinear interface {
	IssueByKey(ctx context.Context, key string) (linear.Issue, error)
	Blockers(ctx context.Context, key string) ([]linear.IssueRef, error)
}

// IWaitRepository is the store of the waiting issues.
type IWaitRepository interface {
	ListOpen(ctx context.Context) ([]domain.Wait, error)
	End(ctx context.Context, key domain.IssueKey, now time.Time) (bool, error)
}

// IWaitStarter starts the run of a waiting issue.
type IWaitStarter interface {
	StartWaiting(ctx context.Context, key domain.IssueKey, blockers []domain.IssueKey) error
}

// IWaitSlack tells the thread of a waiting issue why it did not start.
type IWaitSlack interface {
	Thread(ctx context.Context, channelID, threadTS, text string) error
}

type WaitsData struct {
	Linear  IWaitLinear
	Waits   IWaitRepository
	Starter IWaitStarter
	Slack   IWaitSlack
	// Tick is the pause between two checks of the waits.
	Tick  time.Duration
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

// Waits starts each waiting issue when every issue that blocks it is done. The blockers are the ones the control room
// named and the issue's blocked-by relations in Linear, so a relation the owner adds in Linear holds the issue too.
type Waits struct {
	d WaitsData
}

func NewWaits(d WaitsData) *Waits {
	return &Waits{d: d}
}

// Run checks the waits every tick until the context ends; it returns the context's error then.
func (w *Waits) Run(ctx context.Context) error {
	for {
		if err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("wait check failed")
		}
		if err := w.d.Sleep(ctx, w.d.Tick); err != nil {
			return err
		}
	}
}

// Tick checks every open wait once.
func (w *Waits) Tick(ctx context.Context) error {
	waits, err := w.d.Waits.ListOpen(ctx)
	if err != nil {
		return fmt.Errorf("cannot list the waits: %w", err)
	}
	for _, wait := range waits {
		if err := w.check(ctx, wait); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot check the wait of %s", wait.IssueKey)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

func (w *Waits) check(ctx context.Context, wait domain.Wait) error {
	issue, err := w.d.Linear.IssueByKey(ctx, string(wait.IssueKey))
	if errors.Is(err, domain.ErrNotFound) || err == nil && (issue.StateType == linear.StateCompleted || issue.StateType == linear.StateCanceled) {
		_, err := w.d.Waits.End(ctx, wait.IssueKey, w.d.Now())
		return err
	}
	if err != nil {
		return fmt.Errorf("cannot read issue %s: %w", wait.IssueKey, err)
	}
	blockers, err := w.blockers(ctx, wait)
	if err != nil {
		return err
	}
	keys := make([]domain.IssueKey, 0, len(blockers))
	for _, b := range blockers {
		if b.StateType == linear.StateCanceled {
			return w.endAndTell(ctx, wait, fmt.Sprintf(waitCanceledNote, wait.IssueKey, b.Key, wait.IssueKey))
		}
		if !b.Done() {
			return nil
		}
		keys = append(keys, domain.IssueKey(b.Key))
	}
	ended, err := w.d.Waits.End(ctx, wait.IssueKey, w.d.Now())
	if err != nil || !ended {
		return err
	}
	log.Info().Ctx(ctx).Msgf("blockers of %s are done: starting its run", wait.IssueKey)
	if err := w.d.Starter.StartWaiting(ctx, wait.IssueKey, keys); err != nil {
		w.tell(ctx, wait, fmt.Sprintf(waitStartFailed, wait.IssueKey, err, wait.IssueKey))
		return fmt.Errorf("cannot start waiting issue %s: %w", wait.IssueKey, err)
	}
	return nil
}

// blockers are the issues the control room named and the blocked-by relations of the issue in Linear, each once.
func (w *Waits) blockers(ctx context.Context, wait domain.Wait) ([]linear.IssueRef, error) {
	blockers, err := w.d.Linear.Blockers(ctx, string(wait.IssueKey))
	if err != nil {
		return nil, fmt.Errorf("cannot read the blockers of %s: %w", wait.IssueKey, err)
	}
	for _, key := range wait.After {
		if slices.ContainsFunc(blockers, func(b linear.IssueRef) bool { return strings.EqualFold(b.Key, string(key)) }) {
			continue
		}
		issue, err := w.d.Linear.IssueByKey(ctx, string(key))
		if err != nil {
			return nil, fmt.Errorf("cannot read blocker %s of %s: %w", key, wait.IssueKey, err)
		}
		blockers = append(blockers, linear.IssueRef{Key: issue.Key, Title: issue.Title, State: issue.State, StateType: issue.StateType})
	}
	return blockers, nil
}

func (w *Waits) endAndTell(ctx context.Context, wait domain.Wait, text string) error {
	ended, err := w.d.Waits.End(ctx, wait.IssueKey, w.d.Now())
	if err != nil || !ended {
		return err
	}
	w.tell(ctx, wait, text)
	return nil
}

func (w *Waits) tell(ctx context.Context, wait domain.Wait, text string) {
	if err := w.d.Slack.Thread(context.WithoutCancel(ctx), wait.ChannelID, wait.ThreadTS, text); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot tell the thread of waiting issue %s", wait.IssueKey)
	}
}
