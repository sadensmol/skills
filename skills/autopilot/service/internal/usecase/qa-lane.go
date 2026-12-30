package usecase

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

// ErrLaneBusy refuses a QA or test step while the device has no memory for it.
var ErrLaneBusy = errors.New("no memory for the QA step")

// project completion precedes memory sharing; running proofs retain their admission through result storage.

// IProjects are the project priorities and the measured memory figures of the repos.
type IProjects interface {
	Project(channel string) (config.ProjectLoad, bool)
	Figure(repo string, kind domain.MemoryKind) int
	Store(repo string, kind domain.MemoryKind, mb int) error
}

// grantTimeout is how long a run that the lane woke keeps its memory before it starts its QA step.
const grantTimeout = 30 * time.Minute

// qaIdleTimeout is how long a run in phase qa with no local execution keeps the lane before it yields it.
const qaIdleTimeout = 30 * time.Minute

// mib is one MiB in bytes; the figures are in MiB, written MB.
const mib = 1 << 20

// figureStep rounds a measured peak up to a multiple of it, in MB.
const figureStep = 32

// unmeasuredQAMB is the QA memory in MB that a repo with no measured figure counts as.
const unmeasuredQAMB = 1024

// unmeasuredTestMB is the memory in MB that the owner's test of a repo with no measured figure counts as.
const unmeasuredTestMB = 1024

// owner-test phases change only after the tester confirms readiness; a small process tree alone proves nothing.
type meter struct {
	kind  domain.MemoryKind
	repos []string
	base string
	peak uint64
	slot domain.TestSlot
	started bool
	samples int
	incomplete bool
	valid bool
	resident uint64
	pids []int
}

// meterKey names a meter: the run of a QA step, or the repo of an owner's test.
type meterKey struct {
	run  domain.IssueKey
	repo string
}

// lanePlan is the state of the device that one lane decision reads.
type lanePlan struct {
	active  []domain.Run
	holders []domain.Run
	test    domain.TestSlot
	testing bool
	sample  domain.Resources
}

type laneGrant struct {
	at    time.Time
	phase domain.Phase
}

// Enter lets the run move into phase qa or start a red proof or gate when the device has the memory for it. The
// caller holds the lane decision until it calls the returned func, once the step is on record. A refused run waits
// with its session open: its session gets exit 76 and the resume line once the memory is there.
func (w *ResourceWatch) Enter(ctx context.Context, key domain.IssueKey) (func(), error) {
	w.lane.Lock()
	handedOff := false
	defer func() { if !handedOff { w.lane.Unlock() } }()
	plan, err := w.plan(ctx)
	if err != nil {
		return nil, err
	}
	defer w.d.Guard.LockRun(key)()
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("cannot find the QA admission run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return nil, fmt.Errorf("run %s has ended", key)
	}
	if run.Pause != domain.PauseNone && run.Pause != domain.PauseStep && run.Pause != domain.PauseLane {
		if err := w.d.Runs.SetPauseHit(ctx, key, w.d.Now()); err != nil {
			return nil, fmt.Errorf("cannot record the protected QA wait of run %s: %w", key, err)
		}
		return nil, fmt.Errorf("%w: run %s retains its %s protection", ErrLaneBusy, key, run.Pause)
	}
	if slices.Contains(w.d.Steps.Running(), key) {
		return nil, fmt.Errorf("run %s already has a running QA step", key)
	}
	plan.sample, err = w.d.Sampler.Sample(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot recheck QA admission memory for run %s: %w", key, err)
	}
	if w.d.Limits.Pressure(plan.sample) == domain.PressureCritical || run.Pause == domain.PauseStep && plan.sample.MemTotal == 0 {
		delete(w.grants, key)
		if run.Pause == domain.PauseNone {
			if err := w.d.Runs.SetPause(ctx, key, domain.PauseStep, nil, w.d.Now()); err != nil {
				return nil, fmt.Errorf("cannot retain the critical QA wait of run %s: %w", key, err)
			}
		}
		if err := w.d.Runs.SetPauseHit(ctx, key, w.d.Now()); err != nil {
			return nil, fmt.Errorf("cannot record the unsafe QA admission of run %s: %w", key, err)
		}
		return nil, fmt.Errorf("%w: current memory does not permit QA admission", ErrLaneBusy)
	}
	if run.Pause == domain.PauseStep || run.Pause == domain.PauseLane {
		if !slices.Contains(workPhases, run.Phase) {
			return nil, fmt.Errorf("run %s in phase %s cannot request QA execution", key, run.Phase)
		}
		if run.WorktreeBase != "" {
			tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
			if err != nil {
				return nil, fmt.Errorf("cannot check the QA admission tools of run %s: %w", key, err)
			}
			if len(tools) > 0 {
				return nil, fmt.Errorf("run %s still owns local tool processes", key)
			}
		}
	}
	// grants survive ordinary samples, but not a higher unfinished project, critical memory or owner startup.
	grant, granted := w.grants[key]
	if granted && run.Phase != grant.phase {
		delete(w.grants, key)
		granted = false
	}
	why, err := w.blocked(ctx, plan, key)
	if err != nil {
		return nil, err
	}
	if granted && !plan.testing && projectBarrier(plan.active, w.d.Projects, run) == "" || why == "" {
		if run.Pause != domain.PauseNone {
			if err := w.d.Runs.SetPause(ctx, key, domain.PauseNone, nil, w.d.Now()); err != nil {
				return nil, fmt.Errorf("cannot record QA admission of run %s: %w", key, err)
			}
		}
		delete(w.grants, key)
		w.startQAMeter(ctx, plan, key)
		handedOff = true
		return w.lane.Unlock, nil
	}
	delete(w.grants, key)
	if err := w.waitForLane(ctx, key); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: %s", ErrLaneBusy, why)
}

func (w *ResourceWatch) ForTest(ctx context.Context) error {
	w.lane.Lock()
	defer w.lane.Unlock()
	plan, err := w.plan(ctx)
	if err != nil || !plan.testing {
		return err
	}
	k := meterKey{repo: plan.test.Repo}
	if m := w.meters[k]; m == nil || !m.matches(plan.test) || m.kind != domain.MemoryTestStartup {
		w.meters[k] = &meter{kind: domain.MemoryTestStartup,
			repos: []string{plan.test.Repo}, base: plan.test.Dir, slot: plan.test, started: true}
	}
	_, err = w.parkForTest(ctx, plan, domain.MemoryTestStartup)
	return err
}

func (w *ResourceWatch) TestStartMemory(ctx context.Context, slot domain.TestSlot) (uint64, error) {
	w.lane.Lock()
	defer w.lane.Unlock()
	p, err := w.plan(ctx)
	if err != nil {
		return 0, fmt.Errorf("cannot read startup memory commitments: %w", err)
	}
	if !p.testing || !p.test.SameTest(slot) || !p.test.At.Equal(slot.At) || p.test.Dir != slot.Dir || p.test.Expired(w.d.Now()) {
		return 0, errors.New("the startup no longer holds its original test slot")
	}
	return w.testRequirement(ctx, p, domain.MemoryTestStartup)
}

func (w *ResourceWatch) testRequirement(ctx context.Context, p lanePlan, kind domain.MemoryKind) (uint64, error) {
	percent := w.d.Limits.MemoryHighPercent
	if p.sample.MemTotal == 0 || math.IsNaN(percent) || math.IsInf(percent, 0) || percent <= 0 || percent >= 100 {
		return 0, errors.New("cannot determine the startup safety reserve")
	}
	startup := w.d.Projects.Figure(p.test.Repo, domain.MemoryTestStartup)
	known := startup > 0
	if !known {
		startup = w.d.Projects.Figure(p.test.Repo, domain.MemoryTest)
	}
	if startup <= 0 {
		startup = unmeasuredTestMB
	}
	remaining := uint64(startup) * mib
	if m := w.meters[meterKey{repo: p.test.Repo}]; m != nil && m.matches(p.test) {
		if kind == domain.MemoryTestRuntime && m.kind == domain.MemoryTestRuntime && m.valid {
			remaining = uint64(max(w.d.Projects.Figure(p.test.Repo, domain.MemoryTestRuntime), roundedMemory(m.peak))) * mib
			known = true
		} else if m.kind == domain.MemoryTestStartup {
			remaining = uint64(max(startup, roundedMemory(m.peak))) * mib
		} else if !m.valid {
			remaining = uint64(max(startup, w.d.Projects.Figure(p.test.Repo, domain.MemoryTestRuntime), roundedMemory(m.peak))) * mib
		}
		if m.valid { remaining -= min(remaining, m.resident) }
	}
	qa, _ := w.needOf(ctx, p.holders)
	required := uint64(math.Ceil(float64(p.sample.MemTotal)*percent/100)) + uint64(qa)*mib + remaining
	if !known {
		required = max(required, minTestMemory)
	}
	return required, nil
}

func (w *ResourceWatch) parkForTest(ctx context.Context, p lanePlan, kind domain.MemoryKind) (bool, error) {
	original := p.test
	acted := false
	for p.testing && p.test.SameTest(original) && p.test.At.Equal(original.At) {
		if err := ctx.Err(); err != nil { return acted, err }
		required, err := w.testRequirement(ctx, p, kind)
		if err != nil {
			return acted, err
		}
		if p.sample.MemAvailable >= required {
			return acted, nil
		}
		var candidate *domain.Run
		for _, run := range slices.Backward(p.active) {
			if run.Pause.SessionClosed() || !run.EndedAt.IsZero() || run.WorktreeBase == "" && run.SessionID == "" {
				continue
			}
			if !slices.Contains(workPhases, run.Phase) && !slices.Contains(idlePhases, run.Phase) {
				continue
			}
			if (run.Phase == "planning" || run.Phase == "todo") && w.d.Limits.Pressure(p.sample) != domain.PressureCritical && !slices.Contains(w.d.Steps.Running(), run.IssueKey) {
				tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
				if err != nil {
					return acted, fmt.Errorf("cannot check model-only work beside the owner's test: %w", err)
				}
				if len(tools) == 0 { continue }
			}
			candidate = &run
			break
		}
		if candidate == nil {
			return acted, nil
		}
		if err := w.park(ctx, candidate.IssueKey, domain.PauseTest, fmt.Sprintf("the owner's test of %s has absolute resource priority", p.test.Repo)); err != nil {
			return acted, err
		}
		acted = true
		p, err = w.plan(ctx)
		if err != nil {
			return acted, err
		}
		if !p.testing || !p.test.SameTest(original) || !p.test.At.Equal(original.At) {
			return acted, nil
		}
		if len(p.holders) == 0 {
			if err := w.endTools(ctx, p.active, nil); err != nil {
				return acted, err
			}
			if p.sample, err = w.d.Sampler.Sample(ctx); err != nil {
				return acted, fmt.Errorf("cannot recheck memory after parking owned work: %w", err)
			}
		}
	}
	return acted, nil
}

func (w *ResourceWatch) testRuntimeReady(p lanePlan) bool {
	m := w.meters[meterKey{repo: p.test.Repo}]
	return p.testing && m != nil && m.matches(p.test) && m.kind == domain.MemoryTestRuntime && m.valid
}

func (w *ResourceWatch) TestReady(ctx context.Context, slot domain.TestSlot) error {
	w.lane.Lock()
	defer w.lane.Unlock()
	current, held, err := w.d.Tests.Current()
	if err != nil {
		return fmt.Errorf("cannot read the ready test slot: %w", err)
	}
	if !held || !current.SameTest(slot) || !current.At.Equal(slot.At) || current.Dir != slot.Dir || current.Expired(w.d.Now()) {
		return errors.New("the ready test no longer holds its original slot")
	}
	k := meterKey{repo: current.Repo}
	m := w.meters[k]
	if m == nil || !m.matches(current) {
		m = &meter{kind: domain.MemoryTestStartup, repos: []string{current.Repo}, base: current.Dir, slot: current}
		w.meters[k] = m
	}
	if m.kind == domain.MemoryTestRuntime {
		return w.readTestMeter(ctx, m)
	}
	hadSamples := m.samples > 0
	if err := w.readTestMeter(ctx, m); err != nil {
		return err
	}
	startupPeak := m.peak
	complete := hadSamples && m.started && !m.incomplete
	m.kind = domain.MemoryTestRuntime
	m.peak, m.samples = m.resident, 1
	m.incomplete = false
	if complete {
		if err := w.storeFigure(ctx, current.Repo, domain.MemoryTestStartup, startupPeak); err != nil {
			return err
		}
	}
	return w.storeFigure(ctx, current.Repo, domain.MemoryTestRuntime, m.peak)
}

func (m *meter) matches(slot domain.TestSlot) bool {
	return m.slot.SameTest(slot) && m.slot.At.Equal(slot.At) && m.slot.Dir == slot.Dir && m.slot.AttemptID == slot.AttemptID
}

func (w *ResourceWatch) testReservation(p lanePlan) int {
	if !p.testing {
		return 0
	}
	budget := w.d.Projects.Figure(p.test.Repo, domain.MemoryTestStartup)
	if budget <= 0 {
		budget = w.d.Projects.Figure(p.test.Repo, domain.MemoryTest)
	}
	if budget <= 0 {
		budget = unmeasuredTestMB
	}
	m := w.meters[meterKey{repo: p.test.Repo}]
	if m == nil || !m.matches(p.test) {
		return budget
	}
	if m.kind == domain.MemoryTestRuntime {
		runtimeBudget := max(w.d.Projects.Figure(p.test.Repo, domain.MemoryTestRuntime), roundedMemory(m.peak))
		if m.valid {
			budget = runtimeBudget
		} else {
			budget = max(budget, runtimeBudget)
		}
	} else {
		budget = max(budget, roundedMemory(m.peak))
	}
	if !m.valid {
		return budget
	}
	remaining := uint64(budget)*mib - min(uint64(budget)*mib, m.resident)
	return int((remaining + mib - 1) / mib)
}

// plan reads the runs, the QA steps, the test slot and the memory, with the runs in lane order.
func (w *ResourceWatch) plan(ctx context.Context) (lanePlan, error) {
	active, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return lanePlan{}, fmt.Errorf("cannot list runs: %w", err)
	}
	// a run set aside takes no part in the lane: nothing parks, wakes or waits for it
	active = withoutAside(active)
	p := lanePlan{active: w.inOrder(active)}
	if p.test, p.testing, err = w.d.Tests.Current(); err != nil {
		return lanePlan{}, fmt.Errorf("cannot read the test slot: %w", err)
	}
	if p.sample, err = w.d.Sampler.Sample(ctx); err != nil {
		return lanePlan{}, fmt.Errorf("cannot read the resources: %w", err)
	}
	var excluded []int
	if p.testing {
		if m := w.meters[meterKey{repo: p.test.Repo}]; m != nil && m.matches(p.test) {
			if err := w.readTestMeter(ctx, m); err != nil {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot measure the processes of the owner's test of %s", p.test.Repo)
			}
			excluded = m.pids
		}
	}
	w.readQAMeters(ctx, excluded)
	running := w.d.Steps.Running()
	now := w.d.Now()
	for _, run := range p.active {
		grant, ok := w.grants[run.IssueKey]
		if ok && (now.Sub(grant.at) > grantTimeout || run.Phase != grant.phase || run.Pause.WaitsForLane()) {
			delete(w.grants, run.IssueKey)
			ok = false
		}
		if run.Phase != qaPhase || run.Pause.WaitsForLane() || slices.Contains(running, run.IssueKey) || ok {
			delete(w.idleSince, run.IssueKey)
		}
		if slices.Contains(running, run.IssueKey) || ok || (!run.Pause.WaitsForLane() && run.Phase == qaPhase && !w.idleInQA(ctx, run, now)) {
			p.holders = append(p.holders, run)
		}
	}
	return p, nil
}

// idleInQA reports whether a run in phase qa has shown no local execution for qaIdleTimeout, such as a run that waits
// for the control room: it then holds no QA memory. A run whose execution cannot be read keeps the lane.
func (w *ResourceWatch) idleInQA(ctx context.Context, run domain.Run, now time.Time) bool {
	if run.WorktreeBase == "" {
		return false
	}
	executing, err := w.d.Processes.Execution(ctx, run.WorktreeBase)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the local execution of run %s: it keeps the QA lane", run.IssueKey)
		delete(w.idleSince, run.IssueKey)
		return false
	}
	if len(executing) > 0 {
		delete(w.idleSince, run.IssueKey)
		return false
	}
	since, seen := w.idleSince[run.IssueKey]
	if !seen {
		w.idleSince[run.IssueKey] = now
		return false
	}
	return now.Sub(since) >= qaIdleTimeout
}

func (w *ResourceWatch) inOrder(active []domain.Run) []domain.Run {
	out := slices.Clone(active)
	slices.SortStableFunc(out, runOrder(active, w.d.Projects))
	return out
}

func runOrder(active []domain.Run, projects IControlProjects) func(a, b domain.Run) int {
	priorities := map[string]domain.ProjectPriority{}
	for _, run := range active {
		_, found := priorities[run.Product]
		if !found {
			load, _ := projects.Project(run.Product)
			priorities[run.Product] = load.Priority
		}
	}
	return func(a, b domain.Run) int {
		switch {
		case priorities[a.Product].Before(priorities[b.Product]):
			return -1
		case priorities[b.Product].Before(priorities[a.Product]):
			return 1
		case a.Priority.Before(b.Priority):
			return -1
		case b.Priority.Before(a.Priority):
			return 1
		}
		if a.IssueCreatedAt.IsZero() != b.IssueCreatedAt.IsZero() {
			if a.IssueCreatedAt.IsZero() { return 1 }
			return -1
		}
		if age := a.IssueCreatedAt.Compare(b.IssueCreatedAt); age != 0 { return age }
		return strings.Compare(string(a.IssueKey), string(b.IssueKey))
	}
}

// projectBarrier says which unfinished higher-priority run must finish before run goes on, or "". A run set aside
// holds no barrier: it cannot finish now, so it must not hold the device.
func projectBarrier(active []domain.Run, projects IControlProjects, run domain.Run) string {
	unfinished := slices.DeleteFunc(slices.Clone(active), func(candidate domain.Run) bool {
		return !candidate.EndedAt.IsZero() || candidate.Aside.Set()
	})
	if len(unfinished) == 0 { return "" }
	first := slices.MinFunc(unfinished, runOrder(unfinished, projects))
	current, _ := projects.Project(run.Product)
	selected, _ := projects.Project(first.Product)
	if !selected.Priority.Before(current.Priority) { return "" }
	return fmt.Sprintf("unfinished higher-priority project %s (%s) must complete first", first.Product, first.IssueKey)
}

// need is the QA figure of a run in MB: the sum over the repos it touched, or over its project's repos before it
// touched one. A repo with no figure counts as unmeasuredQAMB, and known is false then.
func (w *ResourceWatch) need(ctx context.Context, run domain.Run) (int, bool) {
	repos := w.reposOf(ctx, run)
	if len(repos) == 0 {
		return unmeasuredQAMB, false
	}
	total, known := 0, true
	for _, repo := range repos {
		figure := w.d.Projects.Figure(repo, domain.MemoryQA)
		if figure == 0 {
			figure, known = unmeasuredQAMB, false
		}
		total += figure
	}
	return total, known
}

func (w *ResourceWatch) reposOf(ctx context.Context, run domain.Run) []string {
	touched, err := w.d.Runs.Repos(ctx, run.IssueKey)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot list the repos of run %s: its project's repos count", run.IssueKey)
	}
	if len(touched) > 0 {
		names := make([]string, 0, len(touched))
		for _, r := range touched {
			names = append(names, r.Repo)
		}
		return names
	}
	load, _ := w.d.Projects.Project(run.Product)
	return load.Repos
}

// needOf sums the QA figures of runs; known is false when one of them has none.
func (w *ResourceWatch) needOf(ctx context.Context, runs []domain.Run) (int, bool) {
	total, known := 0, true
	for _, run := range runs {
		mb, ok := w.need(ctx, run)
		if m := w.meters[meterKey{run: run.IssueKey}]; m != nil {
			mb = max(mb, roundedMemory(m.peak))
			if m.valid {
				remaining := uint64(mb)*mib - min(uint64(mb)*mib, m.resident)
				mb = int((remaining + mib - 1) / mib)
			}
		}
		total += mb
		known = known && ok
	}
	return total, known
}

// room is the available memory in MB less the share the resource watch keeps free.
func (w *ResourceWatch) room(sample domain.Resources) int {
	keep := float64(sample.MemTotal) * w.d.Limits.MemoryHighPercent / 100
	return int((float64(sample.MemAvailable) - keep) / mib)
}

// blocked says why the run of key cannot start a QA step now, or "" when it can. Waiting runs before it in lane
// order keep their memory: a later run never takes what an earlier waiting run needs.
func (w *ResourceWatch) blocked(ctx context.Context, p lanePlan, key domain.IssueKey) (string, error) {
	i := slices.IndexFunc(p.active, func(r domain.Run) bool { return r.IssueKey == key })
	if i < 0 {
		return "", fmt.Errorf("run %s is not active", key)
	}
	run := p.active[i]
	others := slices.DeleteFunc(slices.Clone(p.holders), func(r domain.Run) bool { return r.IssueKey == key })
	var ahead []domain.Run
	for _, r := range p.active[:i] {
		if slices.Contains(workPhases, r.Phase) && r.Pause.WaitsForLane() && !slices.ContainsFunc(p.holders, func(h domain.Run) bool { return h.IssueKey == r.IssueKey }) {
			ahead = append(ahead, r)
		}
	}
	return w.blockedBy(ctx, p, run, others, ahead), nil
}

// blockedBy says why run cannot start a QA step beside others (the QA steps that run or were granted) while ahead
// (earlier runs that wait) keep their memory. A run with no figure counts as unmeasuredQAMB.
func (w *ResourceWatch) blockedBy(ctx context.Context, p lanePlan, run domain.Run, others, ahead []domain.Run) string {
	if w.d.Limits.Pressure(p.sample) == domain.PressureCritical {
		return "the device is critically short of memory"
	}
	if p.testing && !w.testRuntimeReady(p) {
		return fmt.Sprintf("the owner's test of %s is starting or its runtime memory is unverified", p.test.Repo)
	}
	if why := projectBarrier(p.active, w.d.Projects, run); why != "" { return why }
	testFigure := w.testReservation(p)
	if len(others) == 0 && !p.testing && len(ahead) == 0 {
		return ""
	}
	need, _ := w.needOf(ctx, []domain.Run{run})
	used, _ := w.needOf(ctx, others)
	kept, _ := w.needOf(ctx, ahead)
	free := w.room(p.sample) - used - kept - testFigure
	if free >= need {
		return ""
	}
	var parts []string
	if used > 0 {
		parts = append(parts, fmt.Sprintf("the QA of %s holds %d MB", keysOf(others), used))
	}
	if testFigure > 0 {
		parts = append(parts, fmt.Sprintf("the owner's test of %s holds %d MB", p.test.Repo, testFigure))
	}
	if kept > 0 {
		parts = append(parts, fmt.Sprintf("%s go first with %d MB", keysOf(ahead), kept))
	}
	return fmt.Sprintf("it needs %d MB and only %d MB is free for it (%s)", need, max(free, 0), strings.Join(parts, ", "))
}

func keysOf(runs []domain.Run) string {
	keys := make([]string, 0, len(runs))
	for _, r := range runs {
		keys = append(keys, string(r.IssueKey))
	}
	return strings.Join(keys, ", ")
}

// Enter holds the run lock so the queue conversion and refused-step record stay one admission decision.
func (w *ResourceWatch) waitForLane(ctx context.Context, key domain.IssueKey) error {
	run, err := w.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if run.Pause == domain.PauseNone || run.Pause == domain.PauseStep {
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

// balanceLane runs once a tick. It stores the measured figures, gives the runs parked for an ended test their
// sessions back, and wakes each waiting run that the memory covers, in lane order. When the first waiting run that
// does not fit has a higher order than a QA step without a running red proof or gate, that step parks for it. It
// reports whether it acted.
func (w *ResourceWatch) balanceLane(ctx context.Context) (bool, error) {
	w.lane.Lock()
	defer w.lane.Unlock()
	p, err := w.plan(ctx)
	if err != nil {
		return false, err
	}
	for i, run := range p.active {
		if run.Phase != "planning" || run.Pause != domain.PauseLane {
			continue
		}
		if projectBarrier(p.active, w.d.Projects, run) != "" { continue }
		if w.d.Status == nil {
			return false, fmt.Errorf("cannot reconcile the planning QA wait of run %s without status transitions", run.IssueKey)
		}
		if err := w.d.Status.Move(ctx, run.IssueKey, qaPhase); err != nil {
			return false, fmt.Errorf("cannot reconcile the planning QA wait of run %s: %w", run.IssueKey, err)
		}
		p.active[i].Phase = qaPhase
	}
	w.endMeters(ctx, p)
	if p.testing {
		kind := domain.MemoryTestStartup
		if w.testRuntimeReady(p) { kind = domain.MemoryTestRuntime }
		if parked, err := w.parkForTest(ctx, p, kind); err != nil || parked {
			return parked, err
		}
		if !w.testRuntimeReady(p) {
			return false, nil
		}
	}
	if !p.testing {
		if restored, err := w.restoreAfterTest(ctx, p); err != nil || restored {
			return restored, err
		}
	}
	acted := false
	if w.d.Limits.Pressure(p.sample) != domain.PressureCritical {
		for _, run := range slices.Backward(p.active) {
			if !slices.Contains([]domain.Phase{"implementing", "qa", "review"}, run.Phase) ||
				run.Pause.WaitsForLane() || run.Pause.Frozen() || slices.Contains(w.d.Steps.Running(), run.IssueKey) {
				continue
			}
			why := projectBarrier(p.active, w.d.Projects, run)
			if why == "" { continue }
			if run.WorktreeBase == "" {
				if run.Pause == domain.PauseNone {
					if err := w.pauseStep(ctx, run.IssueKey, p.sample); err != nil { return acted, err }
					acted = true
				}
				continue
			}
			tools, err := w.d.Processes.Execution(ctx, run.WorktreeBase)
			if err != nil { return false, fmt.Errorf("cannot check the project handoff of run %s: %w", run.IssueKey, err) }
			if len(tools) > 0 {
				if run.Pause == domain.PauseNone {
					if err := w.pauseStep(ctx, run.IssueKey, p.sample); err != nil { return acted, err }
					acted = true
				}
				continue
			}
			if err := w.park(ctx, run.IssueKey, domain.PauseParked, why); err != nil { return acted, err }
			acted = true
		}
		if acted {
			p, err = w.plan(ctx)
			if err != nil { return acted, err }
			if !p.testing {
				for _, run := range p.active {
					if !slices.Contains([]domain.Phase{"implementing", "qa", "review"}, run.Phase) || run.Pause.WaitsForLane() { continue }
					if run.Pause == domain.PauseStep && projectBarrier(p.active, w.d.Projects, run) == "" {
						if err := w.resume(ctx, run.IssueKey, "it is first in the configured scheduling order"); err != nil { return acted, err }
					}
					break
				}
			}
		}
	}
	if err := w.endTools(ctx, p.active, p.holders); err != nil {
		return false, err
	}
	var ahead []domain.Run
	for i, run := range p.active {
		if !slices.Contains(workPhases, run.Phase) || !run.Pause.WaitsForLane() || slices.ContainsFunc(p.holders, func(h domain.Run) bool { return h.IssueKey == run.IssueKey }) {
			continue
		}
		why := w.blockedBy(ctx, p, run, p.holders, ahead)
		if why == "" {
			if err := w.resume(ctx, run.IssueKey, "the device has the memory for its QA step"); err != nil {
				return acted, err
			}
			if run.Pause == domain.PauseTest && run.Phase != qaPhase {
				return true, nil
			}
			w.grants[run.IssueKey] = laneGrant{at: w.d.Now(), phase: run.Phase}
			// the session that the resume starts again is part of the QA figure: its memory must count once
			if _, metered := w.meters[meterKey{run: run.IssueKey}]; !metered && run.WorktreeBase != "" {
				w.meters[meterKey{run: run.IssueKey}] = &meter{kind: domain.MemoryQA, repos: w.reposOf(ctx, run), base: run.WorktreeBase}
			}
			p.holders = append(p.holders, run)
			acted = true
			continue
		}
		if len(ahead) == 0 && !p.testing && projectBarrier(p.active, w.d.Projects, run) == "" {
			if parked, err := w.makeRoom(ctx, p, run, p.active[i+1:]); err != nil || parked {
				return true, err
			}
		}
		ahead = append(ahead, run)
	}
	return acted, nil
}

func (w *ResourceWatch) makeRoom(ctx context.Context, p lanePlan, waiter domain.Run, later []domain.Run) (bool, error) {
	order := runOrder(p.active, w.d.Projects)
	for _, run := range slices.Backward(later) {
		if order(waiter, run) >= 0 || !slices.ContainsFunc(p.holders, func(h domain.Run) bool { return h.IssueKey == run.IssueKey }) {
			continue
		}
		if slices.Contains(w.d.Steps.Running(), run.IssueKey) {
			continue
		}
		pa, _ := w.d.Projects.Project(waiter.Product)
		pb, _ := w.d.Projects.Project(run.Product)
		if pa.Priority != pb.Priority && run.WorktreeBase != "" {
			executing, err := w.d.Processes.Execution(ctx, run.WorktreeBase)
			if err != nil { return false, fmt.Errorf("cannot protect the current project execution of %s: %w", run.IssueKey, err) }
			if len(executing) > 0 { continue }
		}
		_, granted := w.grants[run.IssueKey]
		if pa.Priority == pb.Priority && waiter.Priority == run.Priority && granted {
			continue
		}
		if pa.Priority == pb.Priority && waiter.Priority == run.Priority && run.WorktreeBase != "" {
			tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
			if err != nil { return false, fmt.Errorf("cannot check the handoff tools of run %s: %w", run.IssueKey, err) }
			if len(tools) > 0 { continue }
		}
		return true, w.park(ctx, run.IssueKey, domain.PauseParked, fmt.Sprintf("%s goes first and needs its memory", waiter.IssueKey))
	}
	return false, nil
}

// startQAMeter measures the QA step of key by the memory of its own processes.
func (w *ResourceWatch) startQAMeter(ctx context.Context, p lanePlan, key domain.IssueKey) {
	if m, ok := w.meters[meterKey{run: key}]; ok {
		m.started = true
		return
	}
	i := slices.IndexFunc(p.active, func(r domain.Run) bool { return r.IssueKey == key })
	if i < 0 || p.active[i].WorktreeBase == "" {
		return
	}
	w.meters[meterKey{run: key}] = &meter{kind: domain.MemoryQA, repos: w.reposOf(ctx, p.active[i]), base: p.active[i].WorktreeBase, started: true}
}

func (w *ResourceWatch) measure(ctx context.Context) {
	w.lane.Lock()
	defer w.lane.Unlock()
	if len(w.meters) == 0 {
		return
	}
	slot, held, err := w.d.Tests.Current()
	if err != nil {
		for k, m := range w.meters {
			if k.repo != "" {
				m.valid, m.incomplete = false, true
			}
		}
		log.Warn().Ctx(ctx).Err(err).Msg("cannot read the test slot for the memory meters")
		return
	}
	var excluded []int
	if held {
		if m := w.meters[meterKey{repo: slot.Repo}]; m != nil && m.matches(slot) {
			if err := w.readTestMeter(ctx, m); err != nil {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot measure the processes of the owner's test of %s", slot.Repo)
			}
			excluded = m.pids
		}
	}
	w.readQAMeters(ctx, excluded)
}

func (w *ResourceWatch) readQAMeters(ctx context.Context, excluded []int) {
	seen := map[int]bool{}
	for _, pid := range excluded {
		seen[pid] = true
	}
	var keys []meterKey
	for k := range w.meters {
		if k.run != "" {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b meterKey) int { return strings.Compare(string(a.run), string(b.run)) })
	for _, k := range keys {
		m := w.meters[k]
		m.valid, m.resident = false, 0
		pids, err := w.d.Processes.Under(ctx, m.base)
		if err != nil {
			m.incomplete = true
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot find the processes of the QA step of %s", k.run)
			continue
		}
		pids = slices.DeleteFunc(pids, func(pid int) bool {
			if seen[pid] {
				return true
			}
			seen[pid] = true
			return false
		})
		used, err := w.d.Processes.Memory(ctx, pids)
		if err != nil {
			m.incomplete = true
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the memory of the QA step of %s", k.run)
			continue
		}
		m.peak = max(m.peak, used)
		m.resident, m.valid = used, true
	}
}

func (w *ResourceWatch) readTestMeter(ctx context.Context, m *meter) error {
	m.valid, m.resident, m.pids = false, 0, nil
	if m.base == "" {
		m.incomplete = true
		return errors.New("the test checkout is unknown")
	}
	pids, err := w.d.Processes.Under(ctx, m.base)
	if err != nil {
		m.incomplete = true
		return fmt.Errorf("cannot find the test processes: %w", err)
	}
	slices.Sort(pids)
	m.pids = slices.Compact(pids)
	if len(m.pids) == 0 {
		m.incomplete = m.incomplete || m.samples > 0
		return errors.New("no live processes in the test checkout")
	}
	used, err := w.d.Processes.Memory(ctx, m.pids)
	if err != nil {
		m.incomplete = true
		return fmt.Errorf("cannot read the test PSS: %w", err)
	}
	if used == 0 {
		m.incomplete = true
		return errors.New("the test processes have no readable PSS")
	}
	m.valid, m.resident = true, used
	m.samples++
	m.peak = max(m.peak, used)
	if m.kind == domain.MemoryTestRuntime {
		if err := w.storeFigure(ctx, m.slot.Repo, m.kind, m.peak); err != nil {
			return err
		}
	}
	return nil
}

func roundedMemory(peak uint64) int {
	return figureStep * int((peak+figureStep*mib-1)/(figureStep*mib))
}

func (w *ResourceWatch) storeFigure(ctx context.Context, repo string, kind domain.MemoryKind, bytes uint64) error {
	if bytes == 0 {
		return nil
	}
	peak := roundedMemory(bytes)
	old := w.d.Projects.Figure(repo, kind)
	if peak <= old {
		return nil
	}
	if err := w.d.Projects.Store(repo, kind, peak); err != nil {
		return fmt.Errorf("cannot store the %s memory of %s: %w", kind, repo, err)
	}
	log.Info().Ctx(ctx).Msgf("sampled the %s memory of %s: %d bytes PSS (rounded %d MiB; previous %d MiB; QA includes agents)", kind, repo, bytes, peak, old)
	return nil
}

// endMeters stores the figure of each meter whose step or test has ended.
func (w *ResourceWatch) endMeters(ctx context.Context, p lanePlan) {
	var excluded []int
	if p.testing {
		if m := w.meters[meterKey{repo: p.test.Repo}]; m != nil && m.matches(p.test) {
			excluded = m.pids
		}
	}
	w.readQAMeters(ctx, excluded)
	for k, m := range w.meters {
		ended := k.run != "" && !slices.ContainsFunc(p.holders, func(h domain.Run) bool { return h.IssueKey == k.run })
		if k.repo != "" {
			ended = !p.testing || !m.matches(p.test)
		}
		if !ended {
			continue
		}
		delete(w.meters, k)
		// a grant that never started its QA step measured only the session, which is no QA figure
		if k.repo != "" || m.incomplete || !m.started {
			continue
		}
		for _, repo := range m.repos {
			if err := w.storeFigure(ctx, repo, m.kind, m.peak); err != nil {
				log.Error().Ctx(ctx).Err(err).Msg("cannot store the measured QA memory")
			}
		}
	}
}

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
	delete(w.grants, key)
	delete(w.meters, meterKey{run: key})
	w.d.Steps.Stop(key)
	closeRunSessions(ctx, w.d.Sessions, run)
	pids, err := w.under(ctx, run)
	if err != nil {
		return err
	}
	// a detached tool, such as a model server, may serve another QA step too: it ends once no QA step runs
	tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
	if err != nil {
		return fmt.Errorf("cannot find the tools of run %s: %w", key, err)
	}
	pids = slices.DeleteFunc(pids, func(pid int) bool { return slices.Contains(tools, pid) })
	if run.Pause.Frozen() {
		pids = append(pids, run.PausedPIDs...)
	}
	slices.Sort(pids)
	if err := w.d.Processes.Kill(slices.Compact(pids)); err != nil {
		return fmt.Errorf("cannot end the processes of run %s: %w", key, err)
	}
	log.Info().Ctx(ctx).Msgf("run %s parked, %d process(es) ended: %s", key, len(pids), why)
	again := "when the device has the memory for it"
	if pause == domain.PauseTest {
		again = "when the test ends"
	}
	w.say(ctx, run, fmt.Sprintf("⏸️ %s parks: %s. Its session is closed to free the memory, and it starts again %s.", key, why, again))
	return nil
}

// endTools ends the detached tools that runs started in their worktrees, such as a model server of a test, of each
// run that holds no QA step now.
func (w *ResourceWatch) endTools(ctx context.Context, active, holders []domain.Run) error {
	for _, run := range active {
		if run.WorktreeBase == "" || slices.ContainsFunc(holders, func(h domain.Run) bool { return h.IssueKey == run.IssueKey }) {
			continue
		}
		if run.Pause == domain.PauseStep && projectBarrier(active, w.d.Projects, run) != "" {
			executing, err := w.d.Processes.Execution(ctx, run.WorktreeBase)
			if err != nil { return fmt.Errorf("cannot protect the project handoff tools of %s: %w", run.IssueKey, err) }
			if len(executing) > 0 { continue }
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

// owner-held QA waits use the common lane order; this pass restores only the other phases.
func (w *ResourceWatch) restoreAfterTest(ctx context.Context, p lanePlan) (bool, error) {
	restored := false
	for _, run := range p.active {
		if run.Pause != domain.PauseTest {
			continue
		}
		// the test ended: a higher unfinished project, not the test, now holds this run's local execution
		if why := projectBarrier(p.active, w.d.Projects, run); why != "" && run.Phase != "planning" && run.Phase != "todo" && slices.Contains(workPhases, run.Phase) {
			if err := w.d.Runs.SetPause(ctx, run.IssueKey, domain.PauseParked, nil, w.d.Now()); err != nil {
				return restored, fmt.Errorf("cannot hand the ended test's pause of run %s to the project barrier: %w", run.IssueKey, err)
			}
			log.Info().Ctx(ctx).Msgf("run %s stays parked after the owner's test ended: %s", run.IssueKey, why)
			continue
		}
		if run.Phase == qaPhase {
			continue
		}
		if !slices.Contains(workPhases, run.Phase) {
			if err := w.d.Runs.SetPause(ctx, run.IssueKey, domain.PauseNone, nil, w.d.Now()); err != nil {
				return restored, fmt.Errorf("cannot clear the test pause of inactive run %s: %w", run.IssueKey, err)
			}
			restored = true
			continue
		}
		if err := w.resume(ctx, run.IssueKey, "the owner's test ended"); err != nil {
			return restored, err
		}
		restored = true
	}
	return restored, nil
}
