package usecase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

// IHeartbeatRuns is the part of the run store that the heartbeat uses.
type IHeartbeatRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
	SetLastPostAt(ctx context.Context, key domain.IssueKey, at time.Time) error
	SetPriority(ctx context.Context, key domain.IssueKey, priority domain.Priority, now time.Time) error
	SetIssueCreatedAt(ctx context.Context, key domain.IssueKey, createdAt, now time.Time) error
}

// IHeartbeatLinear reads the Linear status and the priority of the runs' issues.
type IHeartbeatLinear interface {
	IMirrorLinear
	Priorities(ctx context.Context, keys []string) (map[string]int, error)
}

// IHeartbeatSessions shows the phase of a run under its run session's sidebar row.
type IHeartbeatSessions interface {
	SetInfo(ctx context.Context, sessionID, text string, hideAfter time.Duration) error
}

// phaseLineTicks is how many ticks the phase line outlives its last refresh, so a stopped service leaves no stale line.
const phaseLineTicks = 3

type HeartbeatData struct {
	Registry config.Registry
	// Quiet is the time without a post after which a run gets a heartbeat.
	Quiet time.Duration
	// Tick is the pause between two checks of the runs.
	Tick   time.Duration
	Linear IHeartbeatLinear
	Runs   IHeartbeatRuns
	Asks   IOpenAsks
	Guard  IRunGuard
	// Sessions shows the phase of each run under its run session.
	Sessions IHeartbeatSessions
	Now      func() time.Time
	// Sleep pauses between two checks; it returns the context's error when the context ends.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Heartbeat repairs the Linear status of a run that was quiet for too long, when it no longer matches the run.
// It posts nothing to the thread.
type Heartbeat struct {
	d HeartbeatData
	// gone is the dead session of each run that was already logged, so a dead session is logged once, not each tick
	gone map[domain.IssueKey]string
}

func NewHeartbeat(d HeartbeatData) *Heartbeat {
	return &Heartbeat{d: d, gone: map[domain.IssueKey]string{}}
}

// Run checks the runs every tick until the context ends; it returns the context's error then.
func (h *Heartbeat) Run(ctx context.Context) error {
	for {
		if err := h.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("heartbeat check failed")
		}
		if err := h.d.Sleep(ctx, h.d.Tick); err != nil {
			return err
		}
	}
}

// Tick gives a heartbeat to every active run that has been quiet for the quiet time.
func (h *Heartbeat) Tick(ctx context.Context) error {
	runs, err := h.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list runs: %w", err)
	}
	h.syncPriorities(ctx, runs)
	if err := h.RefreshIssueCreatedAt(ctx); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot refresh tracker issue creation dates; retrying next tick")
	}
	var firstErr error
	for _, run := range runs {
		h.showPhase(ctx, run)
		if err := h.beat(ctx, run); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("heartbeat of run %s failed", run.IssueKey)
			if firstErr == nil {
				firstErr = err
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return firstErr
}

func (h *Heartbeat) RefreshIssueCreatedAt(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	runs, err := h.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list runs missing tracker dates: %w", err)
	}
	for _, run := range runs {
		if !run.IssueCreatedAt.IsZero() {
			continue
		}
		if ctx.Err() != nil {
			return fmt.Errorf("tracker date refresh ended: %w", ctx.Err())
		}
		itemCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		issue, err := h.d.Linear.IssueByKey(itemCtx, string(run.IssueKey))
		stop()
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot read creation date of issue %s; date remains unknown and will retry", run.IssueKey)
			continue
		}
		if issue.Key != string(run.IssueKey) || issue.CreatedAt.IsZero() {
			log.Warn().Ctx(ctx).Msgf("tracker creation date of issue %s is missing or mismatched; date remains unknown and will retry", run.IssueKey)
			continue
		}
		if err := h.d.Runs.SetIssueCreatedAt(ctx, run.IssueKey, issue.CreatedAt, h.d.Now()); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot store tracker creation date of issue %s; will retry", run.IssueKey)
		}
	}
	return nil
}

// syncPriorities copies the Linear priority of each run's issue to the run, so the owner orders the QA lane in Linear.
// It is best effort: a failed read keeps the stored priorities until the next tick.
func (h *Heartbeat) syncPriorities(ctx context.Context, runs []domain.Run) {
	if len(runs) == 0 {
		return
	}
	keys := make([]string, 0, len(runs))
	for _, run := range runs {
		keys = append(keys, string(run.IssueKey))
	}
	read, err := h.d.Linear.Priorities(ctx, keys)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot read the linear priorities of the runs")
		return
	}
	for _, run := range runs {
		n, ok := read[string(run.IssueKey)]
		if !ok {
			continue
		}
		priority, err := domain.PriorityOf(n)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot use the linear priority of run %s", run.IssueKey)
			continue
		}
		if priority == run.Priority {
			continue
		}
		if err := h.d.Runs.SetPriority(ctx, run.IssueKey, priority, h.d.Now()); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot store the priority of run %s", run.IssueKey)
			continue
		}
		log.Info().Ctx(ctx).Msgf("run %s priority %s -> %s", run.IssueKey, run.Priority, priority)
	}
}

// showPhase refreshes the phase line of a run's session. It is best effort: the line only informs the user.
func (h *Heartbeat) showPhase(ctx context.Context, run domain.Run) {
	if run.SessionID == "" || run.Pause.SessionClosed() {
		return
	}
	line := fmt.Sprintf("phase: %s", run.Phase)
	if run.Pause != domain.PauseNone {
		line = fmt.Sprintf("phase: %s, paused (%s)", run.Phase, run.Pause)
	}
	err := h.d.Sessions.SetInfo(ctx, run.SessionID, line, phaseLineTicks*h.d.Tick)
	switch {
	case errors.Is(err, agterm.ErrNoSession):
		if h.gone[run.IssueKey] != run.SessionID {
			h.gone[run.IssueKey] = run.SessionID
			log.Warn().Ctx(ctx).Err(err).Msgf("run %s has no live session: it starts again with its next line", run.IssueKey)
		}
	case err != nil:
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot show the phase of run %s", run.IssueKey)
	default:
		delete(h.gone, run.IssueKey)
	}
}

func (h *Heartbeat) beat(ctx context.Context, listed domain.Run) error {
	if !h.quiet(listed) {
		return nil
	}
	defer h.d.Guard.LockRun(listed.IssueKey)()
	// the lock was free only now: a post or a phase change may have happened since the list
	run, err := h.fresh(ctx, listed)
	if err != nil || run == nil || !h.quiet(*run) {
		return err
	}
	if err := h.d.Runs.SetLastPostAt(ctx, run.IssueKey, h.d.Now()); err != nil {
		return fmt.Errorf("cannot store the heartbeat time: %w", err)
	}
	return h.repairStatus(ctx, *run)
}

// fresh reads the run again; nil means it ended meanwhile.
func (h *Heartbeat) fresh(ctx context.Context, listed domain.Run) (*domain.Run, error) {
	runs, err := h.d.Runs.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot list runs: %w", err)
	}
	for _, r := range runs {
		if r.IssueKey == listed.IssueKey {
			return &r, nil
		}
	}
	return nil, nil
}

func (h *Heartbeat) quiet(run domain.Run) bool {
	last := run.LastPostAt
	if last.IsZero() {
		last = run.CreatedAt
	}
	return h.d.Now().Sub(last) >= h.d.Quiet
}

// repairStatus sets the Linear status back when automation or a person changed it.
// An open ask expects blocked; any other run expects the status of its phase.
func (h *Heartbeat) repairStatus(ctx context.Context, run domain.Run) error {
	expectedPhase := string(run.Phase)
	if _, err := h.d.Asks.FindOpen(ctx, run.IssueKey); err == nil {
		expectedPhase = blockedPhase
	} else if !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("cannot read the asks of run %s: %w", run.IssueKey, err)
	}
	expected, ok := h.d.Registry.Linear.Statuses[expectedPhase]
	if !ok {
		return fmt.Errorf("no linear status is configured for phase %s", expectedPhase)
	}
	mirror := linearMirror{linear: h.d.Linear, registry: h.d.Registry}
	current, err := mirror.current(ctx, run)
	if err != nil {
		return err
	}
	if current == expected {
		return nil
	}
	log.Warn().Ctx(ctx).Msgf("linear status of run %s is %q, expected %q: setting it back", run.IssueKey, current, expected)
	return mirror.set(ctx, run, expectedPhase)
}
