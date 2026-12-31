package usecase

import (
	"context"
	"errors"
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
	Execution(ctx context.Context, dir string) ([]int, error)
	// Memory sums PSS once per PID and fails when a live process cannot be measured.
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
	ProcessControl IProcessControl
	StopJournal IStopJournal
	Runs        IResourceRuns
	Waker       IRunWaker
	Tests       ITestHolder
	Steps       IRunSteps
	Sessions    ISessionCloser
	Guard       IRunGuard
	Status      *Status
	// Asides stores the asides of runs; nil turns the aside off.
	Asides IAsideRuns
	// Location is the owner's timezone, for the times in a thread line; UTC when nil.
	Location *time.Location
	Now         func() time.Time
	// Sleep pauses between two ticks; it returns the context's error when the context ends.
	Sleep func(ctx context.Context, d time.Duration) error
}

// one pressure action per tick lets the load average follow each change; QA admission runs first.
type ResourceWatch struct {
	d    ResourceWatchData
	calm int
	// stops serializes cross-run freeze membership checks; acquire it after the run guard.
	stops sync.Mutex
	// lane serializes every decision about the QA lane and guards grants and meters
	lane sync.Mutex
	// grants are the runs the lane woke for their QA step, with the time and phase; their memory counts until they start it or leave that phase
	grants map[domain.IssueKey]laneGrant
	meters map[meterKey]*meter
	// idleSince is when each run in phase qa was first seen with no local execution
	idleSince map[domain.IssueKey]time.Time
}

func NewResourceWatch(d ResourceWatchData) *ResourceWatch {
	return &ResourceWatch{d: d, grants: map[domain.IssueKey]laneGrant{}, meters: map[meterKey]*meter{}, idleSince: map[domain.IssueKey]time.Time{}}
}

func (w *ResourceWatch) MovePlanning(ctx context.Context, key domain.IssueKey) error {
	w.lane.Lock()
	defer w.lane.Unlock()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find the planning run %s: %w", key, err)
	}
	if run.Aside.Set() {
		return fmt.Errorf("%w: run %s is set aside: %s", ErrLaneBusy, key, run.Aside.Reason)
	}
	if w.d.Status == nil {
		return fmt.Errorf("cannot move run %s to planning without status transitions", key)
	}
	if !run.EndedAt.IsZero() || run.Phase == blockedPhase {
		if err := w.d.Status.Move(ctx, key, "planning"); err != nil {
			return fmt.Errorf("cannot move run %s to planning: %w", key, err)
		}
		return fmt.Errorf("run %s no longer permits planning", key)
	}
	if slices.Contains(w.d.Steps.Running(), key) {
		return w.refusePlanning(ctx, key, "the run still has protected local execution")
	}
	sample, err := w.d.Sampler.Sample(ctx)
	if err != nil {
		return fmt.Errorf("cannot check the planning emergency boundary: %w", err)
	}
	if w.d.Limits.Pressure(sample) == domain.PressureCritical {
		if err := w.freeze(ctx, key, domain.PauseFrozen, fmt.Sprintf("verified critical device memory prevents planning (%s)", sample)); err != nil {
			return fmt.Errorf("cannot protect the planning emergency wait: %w", err)
		}
		return w.refusePlanning(ctx, key, fmt.Sprintf("verified critical device memory prevents planning (%s)", sample))
	}
	if run.Pause.Frozen() && (sample.MemTotal == 0 || sample.MemoryFreePercent() < w.d.Limits.MemoryResumePercent) {
		return w.refusePlanning(ctx, key, "the critical freeze still needs verified memory recovery")
	}
	if run.WorktreeBase != "" {
		tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
		if err != nil {
			return fmt.Errorf("cannot check the local tools of planning run %s: %w", key, err)
		}
		if len(tools) > 0 {
			return w.refusePlanning(ctx, key, "the run still owns local tool processes")
		}
	}
	before := run
	if err := w.d.Status.Move(ctx, key, "planning"); err != nil {
		return fmt.Errorf("cannot move run %s to planning: %w", key, err)
	}
	defer w.d.Guard.LockRun(key)()
	run, err = w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot recheck the planning run %s: %w", key, err)
	}
	if run.Phase != "planning" || !run.EndedAt.IsZero() {
		return fmt.Errorf("run %s no longer permits planning", key)
	}
	if run.Pause != before.Pause || !slices.Equal(run.PausedPIDs, before.PausedPIDs) {
		if err := w.d.Runs.SetPauseHit(ctx, key, w.d.Now()); err != nil {
			return fmt.Errorf("cannot record the protected planning wait of run %s: %w", key, err)
		}
		return fmt.Errorf("%w: run %s acquired a protected resource wait", ErrLaneBusy, key)
	}
	if err := w.unfreeze(ctx, run); err != nil {
		return fmt.Errorf("cannot recover the model-only planning processes: %w", err)
	}
	if run.Pause != domain.PauseNone {
		if err := w.d.Runs.SetPause(ctx, key, domain.PauseNone, nil, w.d.Now()); err != nil {
			return fmt.Errorf("cannot clear the idle execution hold of planning run %s: %w", key, err)
		}
	}
	delete(w.grants, key)
	if run.Pause.SessionClosed() || run.Pause.Frozen() && run.PauseHit {
		if err := w.d.Waker.Deliver(ctx, key, fmt.Sprintf(resumedLine, key)); err != nil {
			retry, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			pause := run.Pause
			if pause.Frozen() { pause = domain.PauseStep }
			if restoreErr := w.d.Runs.SetPause(retry, key, pause, nil, w.d.Now()); restoreErr != nil {
				return fmt.Errorf("cannot retain the failed planning wake of run %s: %w", key, restoreErr)
			}
			if restoreErr := w.d.Runs.SetPauseHit(retry, key, w.d.Now()); restoreErr != nil {
				return fmt.Errorf("cannot record the failed planning wake of run %s: %w", key, restoreErr)
			}
			return fmt.Errorf("cannot wake model-only planning for run %s: %w", key, err)
		}
	}
	return nil
}

func (w *ResourceWatch) refusePlanning(ctx context.Context, key domain.IssueKey, why string) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find the refused planning run %s: %w", key, err)
	}
	if run.Pause != domain.PauseNone {
		if err := w.d.Runs.SetPauseHit(ctx, key, w.d.Now()); err != nil {
			return fmt.Errorf("cannot record the protected planning wait of run %s: %w", key, err)
		}
	}
	return fmt.Errorf("%w: %s", ErrLaneBusy, why)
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
	if err := w.recoverStops(ctx, retryRecordedStops); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("recorded stops need another recovery attempt")
	}
	releaseErr := w.releaseEnded(ctx)
	policyErr := w.tickPolicy(ctx)
	return errors.Join(releaseErr, policyErr)
}

func (w *ResourceWatch) tickPolicy(ctx context.Context) error {
	if err := w.expireAsides(ctx); err != nil {
		return err
	}
	if acted, err := w.balanceLane(ctx); err != nil || acted {
		w.calm = 0
		return err
	}
	if _, held, err := w.d.Tests.Current(); err != nil {
		return fmt.Errorf("cannot check owner-test priority: %w", err)
	} else if held {
		return nil
	}
	all, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list runs: %w", err)
	}
	active := w.inOrder(withoutAside(all))
	sample, err := w.d.Sampler.Sample(ctx)
	if err != nil {
		return fmt.Errorf("cannot read the resources: %w", err)
	}
	pressure := w.d.Limits.Pressure(sample)
	running := w.d.Steps.Running()
	working := slices.DeleteFunc(slices.Clone(active), func(r domain.Run) bool {
		return !slices.Contains(workPhases, r.Phase) || r.Pause.WaitsForLane() ||
			pressure != domain.PressureCritical && (r.Phase == "planning" || r.Phase == "todo") && !slices.Contains(running, r.IssueKey) && r.Pause == domain.PauseNone
	})
	kept := func(i int) bool { return i == 0 }
	for i, run := range working {
		if pressure != domain.PressureCritical && kept(i) && run.Pause == domain.PauseStep {
			w.calm = 0
			return w.resume(ctx, run.IssueKey, "it is first in the configured scheduling order")
		}
	}
	if pressure != domain.PressureCalm {
		w.calm = 0
	}
	if pressure != domain.PressureCritical {
		for _, run := range working {
			if (run.Phase == "planning" || run.Phase == "todo") && !slices.Contains(running, run.IssueKey) &&
				(run.Pause == domain.PauseStep || run.Pause.Frozen() && sample.MemTotal > 0 && sample.MemoryFreePercent() >= w.d.Limits.MemoryResumePercent) {
				if run.Pause.Frozen() && run.WorktreeBase != "" {
					tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
					if err != nil {
						return fmt.Errorf("cannot check the frozen planning tools of run %s: %w", run.IssueKey, err)
					}
					if len(tools) > 0 { continue }
				}
				w.calm = 0
				return w.resume(ctx, run.IssueKey, "model-only planning does not need QA memory")
			}
		}
	}
	switch pressure {
	case domain.PressureCritical:
		for i, run := range slices.Backward(working) {
			if !kept(i) && run.Pause != domain.PauseFrozen {
				return w.freeze(ctx, run.IssueKey, domain.PauseFrozen,
					fmt.Sprintf("⏸️ %s is frozen: the device is short of memory (%s). It goes on when the device has room.", run.IssueKey, sample))
			}
		}
	case domain.PressureHigh:
		for i, run := range slices.Backward(working) {
			if (run.Phase == "planning" || run.Phase == "todo") && !slices.Contains(running, run.IssueKey) {
				continue
			}
			if !kept(i) && run.Pause == domain.PauseNone {
				return w.pauseStep(ctx, run.IssueKey, sample)
			}
		}
	case domain.PressureCalm:
		i := slices.IndexFunc(working, func(r domain.Run) bool {
			return r.Pause != domain.PauseNone && (!r.Pause.Frozen() || sample.MemTotal > 0 && sample.MemoryFreePercent() >= w.d.Limits.MemoryResumePercent)
		})
		if i < 0 {
			w.calm = 0
			return nil
		}
		if w.calm++; w.calm < w.d.ResumeTicks {
			return nil
		}
		w.calm = 0
		return w.resume(ctx, working[i].IssueKey, fmt.Sprintf("the device has room again (%s)", sample))
	case domain.PressureMid:
	}
	return nil
}


// Release lets the processes of an ended run go on, so a cancel never leaves stopped processes behind.
func (w *ResourceWatch) Release(ctx context.Context, key domain.IssueKey) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if err := w.unfreeze(ctx, run); err != nil {
		return err
	}
	if run.Pause == domain.PauseNone {
		return nil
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
	var failures []error
	for _, run := range paused {
		if run.EndedAt.IsZero() {
			continue
		}
		if err := w.Release(ctx, run.IssueKey); err != nil {
			failures = append(failures, fmt.Errorf("cannot release ended run %s: %w", run.IssueKey, err))
			continue
		}
		log.Info().Ctx(ctx).Msgf("run %s ended while paused: its processes go on", run.IssueKey)
	}
	return errors.Join(failures...)
}

// pauseStep makes the run's next step wait.
func (w *ResourceWatch) pauseStep(ctx context.Context, key domain.IssueKey, sample domain.Resources) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() || run.Pause != domain.PauseNone || (run.Phase == "planning" || run.Phase == "todo") && !slices.Contains(w.d.Steps.Running(), key) {
		return nil
	}
	if err := w.d.Runs.SetPause(ctx, key, domain.PauseStep, nil, w.d.Now()); err != nil {
		return fmt.Errorf("cannot pause run %s: %w", key, err)
	}
	log.Info().Ctx(ctx).Msgf("run %s pauses at its next step: %s", key, sample)
	w.say(ctx, run, fmt.Sprintf("⏸️ %s pauses after its current step: the device is busy (%s). It goes on when the device has room.", key, sample))
	return nil
}

func (w *ResourceWatch) freeze(ctx context.Context, key domain.IssueKey, pause domain.Pause, line string) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() || run.Aside.Set() || run.Pause == pause {
		return nil
	}
	if w.d.ProcessControl != nil || w.d.StopJournal != nil {
		stopped, err := w.freezeExecution(ctx, run, pause)
		if err != nil {
			return err
		}
		log.Info().Ctx(ctx).Msgf("run %s frozen (%s), %d process(es)", key, pause, stopped)
		w.say(ctx, run, line)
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
	// a run set aside goes on only when its aside ends
	if !run.EndedAt.IsZero() || run.Pause == domain.PauseNone || run.Aside.Set() {
		return nil
	}
	if run.Phase != "planning" && run.Phase != "todo" {
		active, err := w.d.Runs.ListActive(ctx)
		if err != nil { return fmt.Errorf("cannot check project completion before resuming %s: %w", key, err) }
		if projectBarrier(active, w.d.Projects, run) != "" { return nil }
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
		// a lost wake must keep the wait, so a later tick wakes the idle session again
		retry, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		pause := run.Pause
		if pause.Frozen() { pause = domain.PauseStep }
		if restoreErr := w.d.Runs.SetPause(retry, key, pause, nil, w.d.Now()); restoreErr != nil {
			return fmt.Errorf("cannot retain the failed wake of run %s: %w", key, restoreErr)
		}
		if restoreErr := w.d.Runs.SetPauseHit(retry, key, w.d.Now()); restoreErr != nil {
			return fmt.Errorf("cannot record the failed wake of run %s: %w", key, restoreErr)
		}
		return fmt.Errorf("run %s cannot wake its session %s and keeps its %s wait: %w", key, run.SessionID, pause, err)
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
	for _, pausedRun := range paused {
		if pausedRun.Pause.Frozen() {
			if err := w.releaseForShutdown(ctx, pausedRun.IssueKey); err != nil {
				log.Error().Ctx(ctx).Err(err).Msgf("cannot let run %s go on at shutdown", pausedRun.IssueKey)
			}
		}
	}
}

func (w *ResourceWatch) releaseForShutdown(ctx context.Context, key domain.IssueKey) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot check freeze of %s: %w", key, err)
	}
	if !run.Pause.Frozen() {
		return nil
	}
	if err := w.unfreeze(ctx, run); err != nil {
		return err
	}
	if err := w.d.Runs.SetPause(ctx, key, domain.PauseStep, nil, w.d.Now()); err != nil {
		return fmt.Errorf("cannot store the step pause of %s: %w", key, err)
	}
	return nil
}

func (w *ResourceWatch) unfreeze(ctx context.Context, run domain.Run) error {
	if w.d.ProcessControl != nil || w.d.StopJournal != nil {
		w.stops.Lock()
		defer w.stops.Unlock()
		_, err := w.reconcileStops(ctx, run, releaseStops)
		return err
	}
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
