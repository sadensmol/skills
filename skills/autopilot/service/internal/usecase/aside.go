package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

// AsideMin and AsideMax bound a timed aside: long enough for a temporary cause to clear, short enough that the run
// is tried again the next day at the latest.
const (
	AsideMin = time.Hour
	AsideMax = 48 * time.Hour
)

// ErrAsideStep refuses to set a run aside while its red proof or gate runs: the step finishes first.
var ErrAsideStep = errors.New("a red proof or gate of the run is running")

// IAsideRuns stores the aside of a run.
type IAsideRuns interface {
	SetAside(ctx context.Context, key domain.IssueKey, aside domain.Aside, now time.Time) error
	EndAside(ctx context.Context, key domain.IssueKey, now time.Time) error
}

// withoutAside drops the runs set aside: the scheduler skips them.
func withoutAside(runs []domain.Run) []domain.Run {
	return slices.DeleteFunc(slices.Clone(runs), func(r domain.Run) bool { return r.Aside.Set() })
}

// SetAside releases a run's QA lane place and closes its session. A zero until requires an open owner question.
// A running red proof or gate is never stopped.
func (w *ResourceWatch) SetAside(ctx context.Context, key domain.IssueKey, until time.Time, reason string) error {
	if w.d.Asides == nil {
		return errors.New("the service cannot set runs aside")
	}
	now := w.d.Now()
	if !until.IsZero() && (until.Sub(now) < AsideMin || until.Sub(now) > AsideMax) {
		return fmt.Errorf("an aside lasts from %s to %s", AsideMin, AsideMax)
	}
	w.lane.Lock()
	defer w.lane.Unlock()
	unlock := w.d.Guard.LockRun(key)
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		unlock()
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		unlock()
		return fmt.Errorf("run %s has ended", key)
	}
	if slices.Contains(w.d.Steps.Running(), key) {
		unlock()
		return fmt.Errorf("cannot set run %s aside: %w; try again when it ends", key, ErrAsideStep)
	}
	if until.IsZero() {
		open, err := w.ownerQuestionOpen(ctx, key)
		if err != nil {
			unlock()
			return err
		}
		if !open {
			unlock()
			return fmt.Errorf("run %s cannot wait for the owner without an open owner question; handle the blocker in the control room or use a timed aside", key)
		}
	}
	if err := w.unfreeze(ctx, run); err != nil {
		unlock()
		return err
	}
	if err := w.d.Asides.SetAside(ctx, key, domain.Aside{At: now, Until: until, Reason: reason}, now); err != nil {
		unlock()
		return fmt.Errorf("cannot set run %s aside: %w", key, err)
	}
	unlock()
	if err := w.closeAside(ctx, run); err != nil {
		return err
	}
	when := "It waits for your reply in this thread."
	if !until.IsZero() {
		when = fmt.Sprintf("It is tried again at %s.", until.In(w.location()).Format("Mon 15:04 MST"))
	}
	w.post(ctx, run, fmt.Sprintf("⏸️ %s is set aside: %s. Other work goes first. %s", key, reason, when))
	log.Info().Ctx(ctx).Msgf("run %s set aside until %v: %s", key, until, reason)
	return nil
}

func (w *ResourceWatch) ownerQuestionOpen(ctx context.Context, key domain.IssueKey) (bool, error) {
	if w.d.Status == nil {
		return false, fmt.Errorf("cannot check for an open owner question on run %s", key)
	}
	return w.d.Status.askOpen(ctx, key)
}

// closeAside ends the session and the processes of a run set aside, so it holds no memory.
func (w *ResourceWatch) closeAside(ctx context.Context, run domain.Run) error {
	defer w.d.Guard.LockRun(run.IssueKey)()
	if err := w.d.Runs.SetPause(ctx, run.IssueKey, domain.PauseAside, nil, w.d.Now()); err != nil {
		return fmt.Errorf("cannot pause run %s for its aside: %w", run.IssueKey, err)
	}
	delete(w.grants, run.IssueKey)
	delete(w.meters, meterKey{run: run.IssueKey})
	if run.WorktreeBase == "" && run.SessionID == "" {
		return nil
	}
	closeRunSessions(ctx, w.d.Sessions, run)
	if run.WorktreeBase == "" {
		return nil
	}
	pids, err := w.under(ctx, run)
	if err != nil {
		return err
	}
	tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
	if err != nil {
		return fmt.Errorf("cannot find the tools of run %s: %w", run.IssueKey, err)
	}
	pids = slices.DeleteFunc(pids, func(pid int) bool { return slices.Contains(tools, pid) })
	slices.Sort(pids)
	if err := w.d.Processes.Kill(slices.Compact(pids)); err != nil {
		return fmt.Errorf("cannot end the processes of run %s: %w", run.IssueKey, err)
	}
	return nil
}

// EndAside takes a run set aside back into the schedule, for why. It reports false when the run was not set aside.
// With wake the run session gets the resume line (a blocked run goes to the control room instead); the owner's reply
// passes false, since its own line wakes the session.
func (w *ResourceWatch) EndAside(ctx context.Context, key domain.IssueKey, why string, wake bool) (bool, error) {
	if w.d.Asides == nil {
		return false, nil
	}
	w.lane.Lock()
	defer w.lane.Unlock()
	return w.endAside(ctx, key, why, wake)
}

func (w *ResourceWatch) endAside(ctx context.Context, key domain.IssueKey, why string, wake bool) (bool, error) {
	unlock := w.d.Guard.LockRun(key)
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		unlock()
		return false, fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.Aside.Set() {
		unlock()
		return false, nil
	}
	now := w.d.Now()
	if why == "" {
		switch {
		case run.Aside.Due(now):
			why = "its aside time ended, so it is tried again"
		case run.Aside.ForOwner():
			open, err := w.ownerQuestionOpen(ctx, key)
			if err != nil || open {
				unlock()
				return false, err
			}
			why = "no owner question is open, so Autopilot will handle the blocker"
		default:
			unlock()
			return false, nil
		}
	}
	if err := w.d.Asides.EndAside(ctx, key, now); err != nil {
		unlock()
		return false, fmt.Errorf("cannot end the aside of run %s: %w", key, err)
	}
	if run.Pause == domain.PauseAside {
		if err := w.d.Runs.SetPause(ctx, key, domain.PauseNone, nil, w.d.Now()); err != nil {
			unlock()
			return false, fmt.Errorf("cannot clear the aside pause of run %s: %w", key, err)
		}
	}
	unlock()
	log.Info().Ctx(ctx).Msgf("run %s is back in the schedule: %s", key, why)
	if !run.EndedAt.IsZero() {
		return true, nil
	}
	w.post(ctx, run, fmt.Sprintf("▶️ %s is back in the queue: %s.", key, why))
	if !wake {
		return true, nil
	}
	if run.Phase == blockedPhase || run.SessionID == "" {
		w.tellControl(ctx, run, fmt.Sprintf(
			"autopilot fault %s: the aside ended (%s; it was set aside for: %s); the run is in phase %s; fix: check whether the cause is gone, then run autopilot resume %s, set it aside again, or cancel it",
			key, why, run.Aside.Reason, run.Phase, key))
		return true, nil
	}
	if err := w.d.Waker.Deliver(ctx, key, fmt.Sprintf(resumedLine, key)); err != nil {
		w.tellControl(ctx, run, fmt.Sprintf("autopilot fault %s: the aside ended (%s), but the run session cannot wake: %v; fix: start the run session again", key, why, err))
		return true, fmt.Errorf("run %s is back in the schedule, but cannot wake its session: %w", key, err)
	}
	return true, nil
}

// expireAsides takes back expired timed asides and owner asides without an open question.
func (w *ResourceWatch) expireAsides(ctx context.Context) error {
	if w.d.Asides == nil {
		return nil
	}
	active, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list runs: %w", err)
	}
	now := w.d.Now()
	w.lane.Lock()
	defer w.lane.Unlock()
	for _, run := range active {
		if !run.Aside.Due(now) && !run.Aside.ForOwner() {
			continue
		}
		if _, err := w.endAside(ctx, run.IssueKey, "", true); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot take run %s back from its aside", run.IssueKey)
		}
	}
	return nil
}

func (w *ResourceWatch) location() *time.Location {
	if w.d.Location == nil {
		return time.UTC
	}
	return w.d.Location
}

// post puts a line into the run's thread; a failure is logged, since the aside itself is stored.
func (w *ResourceWatch) post(ctx context.Context, run domain.Run, text string) {
	if w.d.Status == nil {
		log.Info().Ctx(ctx).Msgf("run %s: %s", run.IssueKey, text)
		return
	}
	if err := w.d.Status.postLine(ctx, run, text); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot post the aside line of run %s", run.IssueKey)
	}
}

func (w *ResourceWatch) tellControl(ctx context.Context, run domain.Run, line string) {
	if w.d.Status == nil || w.d.Status.d.Control == nil {
		log.Warn().Ctx(ctx).Msg(line)
		return
	}
	if err := w.d.Status.d.Control.Send(ctx, run.Product, line); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot tell the control room about run %s", run.IssueKey)
	}
}
