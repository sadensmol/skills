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

// ErrLaneBusy refuses a QA or test step while the QA lane is taken.
var ErrLaneBusy = errors.New("the QA lane is taken")

// The QA lane gives the test steps the whole device, one at a time: a run in phase qa, or a red proof or gate that
// runs, holds it. Planning, implementing and PR work go on beside it. An owner's test takes the lane from everyone.
// A run that waits for the lane parks: its session closes, so the lane holder or the test gets the memory.

// Enter lets the run move into phase qa or start a red proof or gate when the lane is free or already the run's. The
// caller holds the lane decision until it calls the returned func, once the step is on record. A refused run waits
// for the lane: its session gets exit 76 and the resume line once the lane is free.
func (w *ResourceWatch) Enter(ctx context.Context, key domain.IssueKey) (func(), error) {
	w.lane.Lock()
	active, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		w.lane.Unlock()
		return nil, fmt.Errorf("cannot list runs: %w", err)
	}
	taken, err := w.laneTaken(active, key)
	if err != nil || taken == "" {
		if err != nil {
			w.lane.Unlock()
			return nil, err
		}
		return w.lane.Unlock, nil
	}
	defer w.lane.Unlock()
	if err := w.waitForLane(ctx, key); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: %s", ErrLaneBusy, taken)
}

// ForTest takes the lane at once for an owner's test that just took the device.
func (w *ResourceWatch) ForTest(ctx context.Context) error {
	active, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list runs: %w", err)
	}
	_, err = w.balanceLane(ctx, active)
	return err
}

// laneTaken says why the lane is not free for key, or "" when it is.
func (w *ResourceWatch) laneTaken(active []domain.Run, key domain.IssueKey) (string, error) {
	test, testing, err := w.d.Tests.Current()
	if err != nil {
		return "", fmt.Errorf("cannot read the test slot: %w", err)
	}
	if testing {
		return fmt.Sprintf("the owner tests %s on the device", test.Repo), nil
	}
	if w.granted != "" && w.granted != key {
		return fmt.Sprintf("%s takes the lane first", w.granted), nil
	}
	for _, other := range w.d.Steps.Running() {
		if other != key {
			return fmt.Sprintf("%s runs its tests", other), nil
		}
	}
	for _, run := range active {
		if run.IssueKey != key && run.Phase == qaPhase && !run.Pause.WaitsForLane() {
			return fmt.Sprintf("%s is in QA", run.IssueKey), nil
		}
	}
	return "", nil
}

// waitForLane records that the run waits for the lane, with its refused step, so the resume wakes its session.
func (w *ResourceWatch) waitForLane(ctx context.Context, key domain.IssueKey) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if run.Pause == domain.PauseNone {
		if err := w.d.Runs.SetPause(ctx, key, domain.PauseLane, nil, w.d.Now()); err != nil {
			return fmt.Errorf("cannot make run %s wait for the QA lane: %w", key, err)
		}
	}
	if err := w.d.Runs.SetPauseHit(ctx, key, w.d.Now()); err != nil {
		return fmt.Errorf("cannot record the refused step of run %s: %w", key, err)
	}
	log.Info().Ctx(ctx).Msgf("run %s waits for the QA lane", key)
	return nil
}

// balanceLane keeps at most one lane holder: during an owner's test none, else the first run in phase qa by priority.
// Each other holder and each waiting run with a live session parks; a free lane goes to the first waiting run, and a
// waiting run with a higher priority than the holder takes the lane from it once no red proof or gate of a holder runs. It reports whether it acted.
func (w *ResourceWatch) balanceLane(ctx context.Context, active []domain.Run) (bool, error) {
	w.lane.Lock()
	defer w.lane.Unlock()
	test, testing, err := w.d.Tests.Current()
	if err != nil {
		return false, fmt.Errorf("cannot read the test slot: %w", err)
	}
	running := w.d.Steps.Running()
	holders := slices.DeleteFunc(slices.Clone(active), func(r domain.Run) bool {
		return r.Pause.WaitsForLane() || (r.Phase != qaPhase && !slices.Contains(running, r.IssueKey))
	})
	w.endGrant(active)
	if !testing && len(holders) > 0 {
		i := slices.IndexFunc(active, func(r domain.Run) bool { return r.Pause.WaitsForLane() })
		stepRuns := slices.ContainsFunc(holders, func(r domain.Run) bool { return slices.Contains(running, r.IssueKey) })
		if i >= 0 && !stepRuns && active[i].Priority.Before(holders[0].Priority) {
			return true, w.takeLane(ctx, active[i], holders)
		}
	}
	keep, why := 1, ""
	switch {
	case testing:
		keep, why = 0, fmt.Sprintf("the owner tests %s on the device", test.Repo)
	case len(holders) > 0:
		why = fmt.Sprintf("%s is in QA", holders[0].IssueKey)
	case len(running) > 0:
		why = fmt.Sprintf("%s runs its tests", running[0])
	}
	if testing || why == "" {
		if err := w.endTools(ctx, active); err != nil {
			return false, err
		}
	}
	if !testing {
		if restored, err := w.restoreAfterTest(ctx, active); err != nil || restored {
			return restored, err
		}
	}
	if why == "" {
		if w.granted != "" {
			return false, nil
		}
		i := slices.IndexFunc(active, func(r domain.Run) bool { return r.Pause.WaitsForLane() })
		if i < 0 {
			return false, nil
		}
		return true, w.resume(ctx, active[i].IssueKey, "the QA lane is free")
	}
	var taken []domain.IssueKey
	for _, run := range holders[min(keep, len(holders)):] {
		taken = append(taken, run.IssueKey)
	}
	pause := domain.PauseParked
	if testing {
		pause = domain.PauseTest
	}
	acted := false
	for _, run := range active {
		if run.Pause != domain.PauseLane && !slices.Contains(taken, run.IssueKey) {
			continue
		}
		if err := w.park(ctx, run.IssueKey, pause, why); err != nil {
			return acted, err
		}
		acted = true
	}
	return acted, nil
}

// takeLane parks every holder and starts the waiting run with the higher priority. No other run gets the lane before
// that run enters QA.
func (w *ResourceWatch) takeLane(ctx context.Context, waiter domain.Run, holders []domain.Run) error {
	why := fmt.Sprintf("%s has a higher priority", waiter.IssueKey)
	for _, run := range holders {
		if err := w.park(ctx, run.IssueKey, domain.PauseParked, why); err != nil {
			return err
		}
	}
	w.granted, w.grantedAt = waiter.IssueKey, w.d.Now()
	return w.resume(ctx, waiter.IssueKey, fmt.Sprintf("it takes the QA lane with priority %s", waiter.Priority))
}

// endGrant frees the lane of a granted run once it holds the lane, waits again, ended, or did not come within
// grantTimeout.
func (w *ResourceWatch) endGrant(active []domain.Run) {
	if w.granted == "" {
		return
	}
	i := slices.IndexFunc(active, func(r domain.Run) bool { return r.IssueKey == w.granted })
	if i < 0 || active[i].Phase == qaPhase || active[i].Pause.WaitsForLane() || w.d.Now().Sub(w.grantedAt) > grantTimeout {
		w.granted = ""
	}
}

const grantTimeout = 30 * time.Minute

// park makes the run wait for the lane with no memory in use: its red proof or gate stops, its sessions close and
// every process left in its worktrees ends. The resume starts the session again from its transcript.
func (w *ResourceWatch) park(ctx context.Context, key domain.IssueKey, pause domain.Pause, why string) error {
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() || run.Pause == domain.PauseParked || run.Pause == domain.PauseTest {
		return nil
	}
	if err := w.d.Runs.SetPause(ctx, key, pause, nil, w.d.Now()); err != nil {
		return fmt.Errorf("cannot park run %s: %w", key, err)
	}
	// the resume line is what starts the session again
	if err := w.d.Runs.SetPauseHit(ctx, key, w.d.Now()); err != nil {
		return fmt.Errorf("cannot park run %s: %w", key, err)
	}
	w.d.Steps.Stop(key)
	closeRunSessions(ctx, w.d.Sessions, run)
	pids, err := w.under(ctx, run)
	if err != nil {
		return err
	}
	// a detached tool, such as a model server, may serve the lane holder too: it ends with the lane
	tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
	if err != nil {
		return fmt.Errorf("cannot find the tools of run %s: %w", key, err)
	}
	pids = slices.DeleteFunc(pids, func(pid int) bool { return slices.Contains(tools, pid) })
	if run.Pause.Frozen() {
		pids = append(pids, run.PausedPIDs...)
	}
	if err := w.d.Processes.Kill(pids); err != nil {
		return fmt.Errorf("cannot end the processes of run %s: %w", key, err)
	}
	log.Info().Ctx(ctx).Msgf("run %s parked for the QA lane, %d process(es) ended: %s", key, len(pids), why)
	again := "when the lane is free"
	if pause == domain.PauseTest {
		again = "when the test ends"
	}
	w.say(ctx, run, fmt.Sprintf("⏸️ %s waits for the QA lane: %s. Its session is closed to free the memory, and it starts again %s.", key, why, again))
	return nil
}

// endTools ends the detached tools that runs started in their worktrees, such as a model server of a test, once no QA
// step needs them: the lane is free, or an owner's test took it.
func (w *ResourceWatch) endTools(ctx context.Context, active []domain.Run) error {
	for _, run := range active {
		if run.WorktreeBase == "" {
			continue
		}
		tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
		if err != nil {
			return fmt.Errorf("cannot find the tools of run %s: %w", run.IssueKey, err)
		}
		if len(tools) == 0 {
			continue
		}
		if err := w.d.Processes.Kill(tools); err != nil {
			return fmt.Errorf("cannot end the tools of run %s: %w", run.IssueKey, err)
		}
		log.Info().Ctx(ctx).Msgf("ended %d tool process(es) of run %s: no QA step needs them", len(tools), run.IssueKey)
	}
	return nil
}

// restoreAfterTest starts again every run that parked for an owner's test that has ended; it reports whether one did.
func (w *ResourceWatch) restoreAfterTest(ctx context.Context, active []domain.Run) (bool, error) {
	restored := false
	for _, run := range active {
		if run.Pause != domain.PauseTest {
			continue
		}
		if err := w.resume(ctx, run.IssueKey, "the owner's test ended"); err != nil {
			return restored, err
		}
		restored = true
	}
	return restored, nil
}
