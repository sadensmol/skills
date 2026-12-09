package usecase

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

// ErrLaneBusy refuses a QA or test step while the device has no memory for it.
var ErrLaneBusy = errors.New("no memory for the QA step")

// The QA lane decides by measured memory. Each repo has a measured peak of its QA steps (a run in phase qa, a red
// proof or a gate) and of the owner's test, in its project file. A QA step starts when the available memory, less
// the memory the other QA steps and the test hold and the memory kept free, covers its figure: light projects run
// their QA steps side by side. A step alone on the device always starts. A repo with no figure yet counts as
// unmeasuredQAMB until the service has measured the memory of its own processes, so it never holds the lane alone.
// Only when the memory is short does the order count: project priority, then issue priority, then the oldest run.
// A run that waits keeps its session. A waiting run parks every run of a lower order whose QA memory it needs, even
// one whose red proof or gate runs: its session closes and its processes end. An owner's test with no room parks
// QA runs too; a test with no figure yet counts as unmeasuredTestMB, so the QA steps that fit beside it go on.

// IProjects are the project priorities and the measured memory figures of the repos.
type IProjects interface {
	Project(channel string) (config.ProjectLoad, bool)
	Figure(repo string, kind domain.MemoryKind) int
	Store(repo string, kind domain.MemoryKind, mb int) error
}

// grantTimeout is how long a run that the lane woke keeps its memory before it starts its QA step.
const grantTimeout = 30 * time.Minute

// mib is one MiB in bytes; the figures are in MiB, written MB.
const mib = 1 << 20

// figureStep rounds a measured peak up to a multiple of it, in MB.
const figureStep = 32

// unmeasuredQAMB is the QA memory in MB that a repo with no measured figure counts as.
const unmeasuredQAMB = 1024

// unmeasuredTestMB is the memory in MB that the owner's test of a repo with no measured figure counts as.
const unmeasuredTestMB = 1024

// meter measures the peak memory of a QA step or of an owner's test, in bytes. A QA step's meter sums the memory of
// the processes in its run's worktrees, so other steps beside it do not change it. A test runs in containers that no
// worktree holds, so its meter is the drop of the available memory below the baseline taken at its start, less what
// the measured QA steps grew by since then.
type meter struct {
	kind  domain.MemoryKind
	repos []string
	// baseline and qaBaseline are the available memory and the memory of the measured QA steps at the test's start
	baseline   uint64
	qaBaseline uint64
	// base is the worktree base of the run of a QA step
	base string
	peak uint64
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
	// running are the runs whose red proof or gate runs now: their memory is already out of the sample
	running []domain.IssueKey
}

// Enter lets the run move into phase qa or start a red proof or gate when the device has the memory for it. The
// caller holds the lane decision until it calls the returned func, once the step is on record. A refused run waits
// with its session open: its session gets exit 76 and the resume line once the memory is there.
func (w *ResourceWatch) Enter(ctx context.Context, key domain.IssueKey) (func(), error) {
	w.lane.Lock()
	plan, err := w.plan(ctx)
	if err != nil {
		w.lane.Unlock()
		return nil, err
	}
	// a run the lane woke for its QA step gets it: the memory it was woken for is kept for it, and a check of a later
	// sample would only send it back to wait
	_, granted := w.grants[key]
	granted = granted || w.highestKey(plan, key)
	why, err := w.blocked(ctx, plan, key)
	if err != nil {
		w.lane.Unlock()
		return nil, err
	}
	if granted || why == "" {
		delete(w.grants, key)
		w.startQAMeter(ctx, plan, key)
		return w.lane.Unlock, nil
	}
	defer w.lane.Unlock()
	if err := w.waitForLane(ctx, key); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: %s", ErrLaneBusy, why)
}

// ForTest makes room for an owner's test that just took the device. When the memory covers its figure beside the QA
// steps, they go on. Else the QA steps park, the lowest order first, until it fits. A repo with no test figure counts
// as unmeasuredTestMB, and its test is measured beside the QA steps that go on.
func (w *ResourceWatch) ForTest(ctx context.Context) error {
	w.lane.Lock()
	defer w.lane.Unlock()
	plan, err := w.plan(ctx)
	if err != nil || !plan.testing {
		return err
	}
	figure := w.d.Projects.Figure(plan.test.Repo, domain.MemoryTest)
	if figure == 0 {
		figure = unmeasuredTestMB
	}
	// read before the parks: the memory of a parked step leaves the QA steps and comes back to the available memory
	qa := w.readQAMeters(ctx)
	holders := slices.Clone(plan.holders)
	for len(holders) > 0 {
		used, _ := w.needOf(ctx, holders)
		if w.room(plan.sample)-used >= figure {
			break
		}
		last := holders[len(holders)-1]
		if err := w.park(ctx, last.IssueKey, domain.PauseTest, fmt.Sprintf("the owner tests %s on the device", plan.test.Repo)); err != nil {
			return err
		}
		holders = holders[:len(holders)-1]
	}
	if len(holders) == 0 {
		if err := w.endTools(ctx, plan.active, nil); err != nil {
			return err
		}
	}
	w.meters[meterKey{repo: plan.test.Repo}] = &meter{kind: domain.MemoryTest, repos: []string{plan.test.Repo},
		baseline: plan.sample.MemAvailable, qaBaseline: qa}
	return nil
}

// plan reads the runs, the QA steps, the test slot and the memory, with the runs in lane order.
func (w *ResourceWatch) plan(ctx context.Context) (lanePlan, error) {
	active, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return lanePlan{}, fmt.Errorf("cannot list runs: %w", err)
	}
	p := lanePlan{active: w.inOrder(active)}
	if p.test, p.testing, err = w.d.Tests.Current(); err != nil {
		return lanePlan{}, fmt.Errorf("cannot read the test slot: %w", err)
	}
	if p.sample, err = w.d.Sampler.Sample(ctx); err != nil {
		return lanePlan{}, fmt.Errorf("cannot read the resources: %w", err)
	}
	running := w.d.Steps.Running()
	p.running = running
	now := w.d.Now()
	for _, run := range p.active {
		granted, ok := w.grants[run.IssueKey]
		if ok && now.Sub(granted) > grantTimeout {
			delete(w.grants, run.IssueKey)
			ok = false
		}
		if ok || (!run.Pause.WaitsForLane() && (run.Phase == qaPhase || slices.Contains(running, run.IssueKey))) {
			p.holders = append(p.holders, run)
		}
	}
	return p, nil
}

// inOrder sorts the runs for the lane: project priority first, then the order of ListActive (issue priority, then the
// oldest).
func (w *ResourceWatch) inOrder(active []domain.Run) []domain.Run {
	rank := func(r domain.Run) domain.ProjectPriority {
		load, _ := w.d.Projects.Project(r.Product)
		return load.Priority
	}
	out := slices.Clone(active)
	slices.SortStableFunc(out, func(a, b domain.Run) int {
		pa, pb := rank(a), rank(b)
		switch {
		case pa.Before(pb):
			return -1
		case pb.Before(pa):
			return 1
		}
		return 0
	})
	return out
}

// highestKey reports whether the run of key belongs to a project of the highest priority: such a run never waits.
func (w *ResourceWatch) highestKey(p lanePlan, key domain.IssueKey) bool {
	i := slices.IndexFunc(p.active, func(r domain.Run) bool { return r.IssueKey == key })
	return i >= 0 && w.highest(p.active[i])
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
		if r.Pause.WaitsForLane() && !slices.ContainsFunc(p.holders, func(h domain.Run) bool { return h.IssueKey == r.IssueKey }) {
			ahead = append(ahead, r)
		}
	}
	return w.blockedBy(ctx, p, run, others, ahead), nil
}

// blockedBy says why run cannot start a QA step beside others (the QA steps that run or were granted) while ahead
// (earlier runs that wait) keep their memory. A run with no figure counts as unmeasuredQAMB.
func (w *ResourceWatch) blockedBy(ctx context.Context, p lanePlan, run domain.Run, others, ahead []domain.Run) string {
	if w.highest(run) {
		return ""
	}
	testFigure := 0
	if p.testing {
		if testFigure = w.d.Projects.Figure(p.test.Repo, domain.MemoryTest); testFigure == 0 {
			testFigure = unmeasuredTestMB
		}
	}
	if len(others) == 0 && !p.testing && len(ahead) == 0 {
		return ""
	}
	// a running red proof or gate already uses its memory, so the sample shows it: count only the steps still to come
	others = slices.DeleteFunc(slices.Clone(others), func(r domain.Run) bool { return slices.Contains(p.running, r.IssueKey) })
	need, _ := w.need(ctx, run)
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

// waitForLane records that the run waits for memory, with its refused step, so the resume wakes its session.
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
	w.endMeters(ctx, p)
	if !p.testing {
		if restored, err := w.restoreAfterTest(ctx, p.active); err != nil || restored {
			return restored, err
		}
	}
	if err := w.endTools(ctx, p.active, p.holders); err != nil {
		return false, err
	}
	acted := false
	var ahead []domain.Run
	for i, run := range p.active {
		if !run.Pause.WaitsForLane() || slices.ContainsFunc(p.holders, func(h domain.Run) bool { return h.IssueKey == run.IssueKey }) {
			continue
		}
		if run.Pause == domain.PauseTest {
			// it starts again when the test ends, and it keeps its memory like any earlier waiting run: Enter counts
			// it too, so a later run woken past it would only be refused again
			ahead = append(ahead, run)
			continue
		}
		why := w.blockedBy(ctx, p, run, p.holders, ahead)
		if why == "" {
			if err := w.resume(ctx, run.IssueKey, "the device has the memory for its QA step"); err != nil {
				return acted, err
			}
			w.grants[run.IssueKey] = w.d.Now()
			p.holders = append(p.holders, run)
			acted = true
			continue
		}
		if len(ahead) == 0 && !p.testing {
			if parked, err := w.makeRoom(ctx, p, run, p.active[i+1:]); err != nil || parked {
				return true, err
			}
		}
		ahead = append(ahead, run)
	}
	return acted, nil
}

// makeRoom parks the QA step of the lowest order that the waiter outranks, also when its red proof or gate runs: a
// higher priority always gets the memory. One step parks per tick, so the memory it frees shows before the next
// decision. It reports whether it parked one.
func (w *ResourceWatch) makeRoom(ctx context.Context, p lanePlan, waiter domain.Run, later []domain.Run) (bool, error) {
	for _, run := range slices.Backward(later) {
		if !w.outranks(waiter, run) || !slices.ContainsFunc(p.holders, func(h domain.Run) bool { return h.IssueKey == run.IssueKey }) {
			continue
		}
		return true, w.park(ctx, run.IssueKey, domain.PauseParked, fmt.Sprintf("%s has a higher priority and needs its memory", waiter.IssueKey))
	}
	return false, nil
}

// outranks says whether a has a higher project priority than b, or the same one and a higher issue priority.
func (w *ResourceWatch) outranks(a, b domain.Run) bool {
	pa, _ := w.d.Projects.Project(a.Product)
	pb, _ := w.d.Projects.Project(b.Product)
	if pa.Priority != pb.Priority {
		return pa.Priority.Before(pb.Priority)
	}
	return a.Priority.Before(b.Priority)
}

// startQAMeter measures the QA step of key by the memory of its own processes.
func (w *ResourceWatch) startQAMeter(ctx context.Context, p lanePlan, key domain.IssueKey) {
	if _, ok := w.meters[meterKey{run: key}]; ok {
		return
	}
	i := slices.IndexFunc(p.active, func(r domain.Run) bool { return r.IssueKey == key })
	if i < 0 || p.active[i].WorktreeBase == "" {
		return
	}
	w.meters[meterKey{run: key}] = &meter{kind: domain.MemoryQA, repos: w.reposOf(ctx, p.active[i]), base: p.active[i].WorktreeBase}
}

// measure lowers each meter to the available memory now.
func (w *ResourceWatch) measure(ctx context.Context) {
	w.lane.Lock()
	defer w.lane.Unlock()
	if len(w.meters) == 0 {
		return
	}
	sample, err := w.d.Sampler.Sample(ctx)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot read the memory for the QA meters")
		return
	}
	w.measureTests(sample, w.readQAMeters(ctx))
}

// readQAMeters raises the meter of each QA step to the memory its processes hold now, and returns the sum of that
// memory in bytes. The caller holds the lane.
func (w *ResourceWatch) readQAMeters(ctx context.Context) uint64 {
	var total uint64
	for k, m := range w.meters {
		if m.base == "" {
			continue
		}
		pids, err := w.d.Processes.Under(ctx, m.base)
		if err == nil {
			var used uint64
			if used, err = w.d.Processes.Memory(ctx, pids); err == nil {
				m.peak = max(m.peak, used)
				total += used
				continue
			}
		}
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the memory of the QA step of %s", k.run)
	}
	return total
}

// measureTests raises the meter of each owner's test to the drop of the available memory below its baseline, less
// what the measured QA steps (qa, in bytes) grew by since the test started.
func (w *ResourceWatch) measureTests(sample domain.Resources, qa uint64) {
	for _, m := range w.meters {
		if m.base != "" {
			continue
		}
		if start, now := m.baseline+m.qaBaseline, sample.MemAvailable+qa; start > now {
			m.peak = max(m.peak, start-now)
		}
	}
}

// endMeters stores the figure of each meter whose step or test has ended.
func (w *ResourceWatch) endMeters(ctx context.Context, p lanePlan) {
	w.measureTests(p.sample, w.readQAMeters(ctx))
	for k, m := range w.meters {
		ended := k.run != "" && !slices.ContainsFunc(p.holders, func(h domain.Run) bool { return h.IssueKey == k.run })
		if k.repo != "" {
			ended = !p.testing || p.test.Repo != k.repo
		}
		if !ended {
			continue
		}
		delete(w.meters, k)
		peak := figureStep * int((m.peak+figureStep*mib-1)/(figureStep*mib))
		peak = max(peak, figureStep)
		for _, repo := range m.repos {
			old := w.d.Projects.Figure(repo, m.kind)
			log.Info().Ctx(ctx).Msgf("measured the %s memory of %s: %d MB (stored %d MB)", m.kind, repo, peak, old)
			if peak <= old {
				continue
			}
			if err := w.d.Projects.Store(repo, m.kind, peak); err != nil {
				log.Error().Ctx(ctx).Err(err).Msgf("cannot store the %s memory of %s", m.kind, repo)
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
	if err := w.d.Processes.Kill(pids); err != nil {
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

// laneOrder compares two runs for a pressure decision: the run in phase qa first, then lane order.
func laneOrder(inOrder []domain.Run) func(a, b domain.Run) int {
	return func(a, b domain.Run) int {
		if c := cmp.Compare(boolRank(a.Phase != qaPhase), boolRank(b.Phase != qaPhase)); c != 0 {
			return c
		}
		return cmp.Compare(slices.IndexFunc(inOrder, func(r domain.Run) bool { return r.IssueKey == a.IssueKey }),
			slices.IndexFunc(inOrder, func(r domain.Run) bool { return r.IssueKey == b.IssueKey }))
	}
}
