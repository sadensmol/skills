package usecase

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

// IResourceSampler reads the memory and the load of the device.
type IResourceSampler interface {
	Sample(ctx context.Context) (domain.Resources, error)
}

// IRunProcesses finds, stops and continues the processes of a run.
type IRunProcesses interface {
	Under(ctx context.Context, dir string) ([]int, error)
	Stop(pids []int) error
	Continue(pids []int) error
	Kill(pids []int) error
	Tools(ctx context.Context, dir string) ([]int, error)
	// Memory is the resident memory of the processes in bytes.
	Memory(ctx context.Context, pids []int) (uint64, error)
}

// IResourceRuns is the part of the run store that the resource watch uses.
type IResourceRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
	ListPaused(ctx context.Context) ([]domain.Run, error)
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	SetPause(ctx context.Context, key domain.IssueKey, pause domain.Pause, pids []int, now time.Time) error
	SetPauseHit(ctx context.Context, key domain.IssueKey, now time.Time) error
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
}

// ITestHolder tells whether an owner's test holds the device.
type ITestHolder interface {
	Current() (domain.TestSlot, bool, error)
}

// IRunSteps lists and stops the red proofs and gates that the service runs; a stopped step answers exit 76.
type IRunSteps interface {
	Running() []domain.IssueKey
	Stop(key domain.IssueKey)
}

// resumedLine is the line a run session gets when its pause ends after one of its steps was refused.
const resumedLine = "autopilot resumed %s: continue the run"

// workPhases are the phases in which a run session works and uses the device; only these runs pause.
var workPhases = []domain.Phase{"todo", "planning", "implementing", "qa", "review"}

type ResourceWatchData struct {
	Limits domain.ResourceLimits
	// ResumeTicks is how many calm ticks in a row let one paused run go on.
	ResumeTicks int
	Tick        time.Duration
	// MeterTick is how often the memory is read while a QA step or a test is measured.
	MeterTick time.Duration
	Projects  IProjects
	Sampler     IResourceSampler
	Processes   IRunProcesses
	Runs        IResourceRuns
	Waker       IRunWaker
	Tests       ITestHolder
	Steps       IRunSteps
	Sessions    ISessionCloser
	Guard       IRunGuard
	Now         func() time.Time
	// Sleep pauses between two ticks; it returns the context's error when the context ends.
	Sleep func(ctx context.Context, d time.Duration) error
}

// ResourceWatch keeps the device usable. The first working run in lane order, and every run of a highest priority
// project, always go on: a run in phase qa, then
// project priority, issue priority and age. Under high pressure the last working run that still goes on pauses at
// its next step; under critical memory the last working run that is not frozen yet freezes at once. Once the device
// is calm for ResumeTicks ticks, the first paused run goes on. It acts on one run per tick, so the load average can
// follow each change. The QA lane (qa-lane.go) comes first.
type ResourceWatch struct {
	d    ResourceWatchData
	calm int
	// lane serializes every decision about the QA lane and guards grants and meters
	lane sync.Mutex
	// grants are the runs the lane woke for their QA step, with the time; their memory counts until they start it
	grants map[domain.IssueKey]time.Time
	meters map[meterKey]*meter
}

func NewResourceWatch(d ResourceWatchData) *ResourceWatch {
	return &ResourceWatch{d: d, grants: map[domain.IssueKey]time.Time{}, meters: map[meterKey]*meter{}}
}

// Run checks the device every tick until the context ends, then lets every frozen run go on to its next step:
// no process stays stopped while no watch can continue it.
func (w *ResourceWatch) Run(ctx context.Context) error {
	defer w.unfreezeAll(context.WithoutCancel(ctx))
	go w.runMeters(ctx)
	for {
		if err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("resource check failed")
		}
		if err := w.d.Sleep(ctx, w.d.Tick); err != nil {
			return err
		}
	}
}

// runMeters reads the memory each MeterTick while a QA step or a test is measured, until the context ends.
func (w *ResourceWatch) runMeters(ctx context.Context) {
	ticker := time.NewTicker(w.d.MeterTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.measure(ctx)
		}
	}
}

// Tick checks the device once and pauses or resumes at most one run.
func (w *ResourceWatch) Tick(ctx context.Context) error {
	if err := w.releaseEnded(ctx); err != nil {
		return err
	}
	if acted, err := w.balanceLane(ctx); err != nil || acted {
		w.calm = 0
		return err
	}
	all, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list runs: %w", err)
	}
	active := w.inOrder(all)
	working := slices.DeleteFunc(slices.Clone(active), func(r domain.Run) bool {
		return !slices.Contains(workPhases, r.Phase) || r.Pause.WaitsForLane()
	})
	// a run in phase qa comes first, so the pressure never stalls a QA step; then the lane order
	slices.SortStableFunc(working, laneOrder(active))
	// the first working run and every run of a highest priority project always go on
	kept := func(i int, r domain.Run) bool { return i == 0 || w.highest(r) }
	for i, run := range working {
		if kept(i, run) && run.Pause != domain.PauseNone {
			w.calm = 0
			why := "it is the oldest working run now"
			if i > 0 {
				why = "its project has the highest priority"
			}
			return w.resume(ctx, run.IssueKey, why)
		}
	}
	sample, err := w.d.Sampler.Sample(ctx)
	if err != nil {
		return fmt.Errorf("cannot read the resources: %w", err)
	}
	pressure := w.d.Limits.Pressure(sample)
	if pressure != domain.PressureCalm {
		w.calm = 0
	}
	switch pressure {
	case domain.PressureCritical:
		for i, run := range slices.Backward(working) {
			if !kept(i, run) && run.Pause != domain.PauseFrozen {
				return w.freeze(ctx, run.IssueKey, domain.PauseFrozen,
					fmt.Sprintf("⏸️ %s is frozen: the device is short of memory (%s). It goes on when the device has room.", run.IssueKey, sample))
			}
		}
	case domain.PressureHigh:
		for i, run := range slices.Backward(working) {
			if !kept(i, run) && run.Pause == domain.PauseNone {
				return w.pauseStep(ctx, run.IssueKey, sample)
			}
		}
	case domain.PressureCalm:
		i := slices.IndexFunc(active, func(r domain.Run) bool { return r.Pause != domain.PauseNone && !r.Pause.WaitsForLane() })
		if i < 0 {
			w.calm = 0
			return nil
		}
		if w.calm++; w.calm < w.d.ResumeTicks {
			return nil
		}
		w.calm = 0
		return w.resume(ctx, active[i].IssueKey, fmt.Sprintf("the device has room again (%s)", sample))
	case domain.PressureMid:
	}
	return nil
}

// highest reports whether the run's project has the highest priority: the resource watch never pauses such a run.
func (w *ResourceWatch) highest(run domain.Run) bool {
	load, _ := w.d.Projects.Project(run.Product)
	return load.Priority == domain.ProjectHighest
}

// Release lets the processes of an ended run go on, so a cancel never leaves stopped processes behind.
func (w *ResourceWatch) Release(ctx context.Context, key domain.IssueKey) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if run.Pause == domain.PauseNone {
		return nil
	}
	if err := w.unfreeze(ctx, run); err != nil {
		return err
	}
	if err := w.d.Runs.SetPause(ctx, key, domain.PauseNone, nil, w.d.Now()); err != nil {
		return fmt.Errorf("cannot clear the pause of run %s: %w", key, err)
	}
	return nil
}

func (w *ResourceWatch) releaseEnded(ctx context.Context) error {
	paused, err := w.d.Runs.ListPaused(ctx)
	if err != nil {
		return fmt.Errorf("cannot list paused runs: %w", err)
	}
	for _, run := range paused {
		if run.EndedAt.IsZero() {
			continue
		}
		if err := w.Release(ctx, run.IssueKey); err != nil {
			return err
		}
		log.Info().Ctx(ctx).Msgf("run %s ended while paused: its processes go on", run.IssueKey)
	}
	return nil
}

// pauseStep makes the run's next step wait.
func (w *ResourceWatch) pauseStep(ctx context.Context, key domain.IssueKey, sample domain.Resources) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() || run.Pause != domain.PauseNone {
		return nil
	}
	if err := w.d.Runs.SetPause(ctx, key, domain.PauseStep, nil, w.d.Now()); err != nil {
		return fmt.Errorf("cannot pause run %s: %w", key, err)
	}
	log.Info().Ctx(ctx).Msgf("run %s pauses at its next step: %s", key, sample)
	w.say(ctx, run, fmt.Sprintf("⏸️ %s pauses after its current step: the device is busy (%s). It goes on when the device has room.", key, sample))
	return nil
}

// freeze stops every process of the run and stores pause; line goes to the thread. Each process is stored before it
// stops, so none stays stopped unknown.
func (w *ResourceWatch) freeze(ctx context.Context, key domain.IssueKey, pause domain.Pause, line string) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() || run.Pause == pause {
		return nil
	}
	var stopped []int
	if run.Pause.Frozen() {
		stopped = slices.Clone(run.PausedPIDs)
	}
	// a second pass catches the processes that a stopping parent started meanwhile
	for pass := range 2 {
		found, err := w.under(ctx, run)
		if err != nil {
			return err
		}
		fresh := slices.DeleteFunc(found, func(pid int) bool { return slices.Contains(stopped, pid) })
		if pass > 0 && len(fresh) == 0 {
			break
		}
		stopped = append(stopped, fresh...)
		if err := w.d.Runs.SetPause(ctx, key, pause, stopped, w.d.Now()); err != nil {
			return fmt.Errorf("cannot freeze run %s: %w", key, err)
		}
		if err := w.d.Processes.Stop(fresh); err != nil {
			return fmt.Errorf("cannot freeze run %s: %w", key, err)
		}
	}
	log.Info().Ctx(ctx).Msgf("run %s frozen (%s), %d process(es)", key, pause, len(stopped))
	w.say(ctx, run, line)
	return nil
}

func (w *ResourceWatch) resume(ctx context.Context, key domain.IssueKey, why string) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() || run.Pause == domain.PauseNone {
		return nil
	}
	if err := w.unfreeze(ctx, run); err != nil {
		return err
	}
	if err := w.d.Runs.SetPause(ctx, key, domain.PauseNone, nil, w.d.Now()); err != nil {
		return fmt.Errorf("cannot resume run %s: %w", key, err)
	}
	log.Info().Ctx(ctx).Msgf("run %s goes on: %s", key, why)
	w.say(ctx, run, fmt.Sprintf("▶️ %s goes on: %s.", key, why))
	if !run.PauseHit {
		return nil
	}
	if err := w.d.Waker.Deliver(ctx, key, fmt.Sprintf(resumedLine, key)); err != nil {
		return fmt.Errorf("run %s goes on, but cannot wake its session %s: %w", key, run.SessionID, err)
	}
	return nil
}

// unfreezeAll lets every frozen run go on to its next step, where it waits as a step pause.
func (w *ResourceWatch) unfreezeAll(ctx context.Context) {
	paused, err := w.d.Runs.ListPaused(ctx)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("cannot list paused runs: frozen runs may stay stopped")
		return
	}
	for _, run := range paused {
		if !run.Pause.Frozen() {
			continue
		}
		if err := w.unfreeze(ctx, run); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot let run %s go on", run.IssueKey)
			continue
		}
		if err := w.d.Runs.SetPause(ctx, run.IssueKey, domain.PauseStep, nil, w.d.Now()); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot store the pause of run %s", run.IssueKey)
		}
	}
}

// unfreeze continues the stored processes of a frozen run and any process in its worktrees.
func (w *ResourceWatch) unfreeze(ctx context.Context, run domain.Run) error {
	if !run.Pause.Frozen() {
		return nil
	}
	found, err := w.under(ctx, run)
	if err != nil {
		return err
	}
	pids := append(slices.Clone(run.PausedPIDs), found...)
	slices.Sort(pids)
	if err := w.d.Processes.Continue(slices.Compact(pids)); err != nil {
		return fmt.Errorf("cannot let run %s go on: %w", run.IssueKey, err)
	}
	return nil
}

func (w *ResourceWatch) under(ctx context.Context, run domain.Run) ([]int, error) {
	if run.WorktreeBase == "" {
		return nil, nil
	}
	pids, err := w.d.Processes.Under(ctx, run.WorktreeBase)
	if err != nil {
		return nil, fmt.Errorf("cannot find the processes of run %s: %w", run.IssueKey, err)
	}
	return pids, nil
}

// say logs a pause or resume line. It never goes to the thread: the owner reads pauses with `autopilot runs`.
func (w *ResourceWatch) say(ctx context.Context, run domain.Run, text string) {
	log.Info().Ctx(ctx).Msgf("run %s: %s", run.IssueKey, text)
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
