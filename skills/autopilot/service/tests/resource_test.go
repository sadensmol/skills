package tests

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	oldRunKey = domain.IssueKey("ACM-1")
	midRunKey = domain.IssueKey("ACM-2")
	newRunKey = domain.IssueKey("ACM-3")
)

// gib is one GiB in bytes; a device of 10 GiB keeps 12% (1.2 GiB) free, so 4.8 GiB is free for QA on a calm one.
const gib = 1 << 30

const (
	widgetsRepo  = "widgets-app"
	gadgetsRepo  = "gadgets-app"
	lightQA      = 100
	heavyQA      = 3000
	measuredTest = 500
)

var (
	calmDevice     = domain.Resources{MemTotal: 10 * gib, MemAvailable: 6 * gib, Load1: 1, CPUs: 4}
	midDevice      = domain.Resources{MemTotal: 10 * gib, MemAvailable: 2 * gib, Load1: 1, CPUs: 4}
	busyDevice     = domain.Resources{MemTotal: 10 * gib, MemAvailable: 6 * gib, Load1: 8, CPUs: 4}
	criticalDevice = domain.Resources{MemTotal: 10 * gib, MemAvailable: gib / 4, Load1: 1, CPUs: 4}
	testLimits     = domain.ResourceLimits{
		MemoryCriticalPercent: 5, MemoryHighPercent: 12, MemoryResumePercent: 25, LoadHigh: 1.5, LoadResume: 0.9,
	}
)

// fakeDevice is the sampler and the process table of the device.
type fakeDevice struct {
	mu        sync.Mutex
	// memory is the resident memory of each process in bytes
	memory    map[int]uint64
	sample    domain.Resources
	pids      map[string][]int
	tools     map[string][]int
	stopped   []int
	continued []int
	killed    []int
	// inUse is the memory in bytes of each running gate: it is out of the available memory, as on a real device
	inUse map[domain.IssueKey]uint64
}

func (d *fakeDevice) Sample(context.Context) (domain.Resources, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sample := d.sample
	for _, b := range d.inUse {
		sample.MemAvailable -= min(b, sample.MemAvailable)
	}
	return sample, nil
}

func (d *fakeDevice) use(key domain.IssueKey, b uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inUse == nil {
		d.inUse = map[domain.IssueKey]uint64{}
	}
	if b == 0 {
		delete(d.inUse, key)
		return
	}
	d.inUse[key] = b
}

func (d *fakeDevice) Under(_ context.Context, dir string) ([]int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int(nil), d.pids[dir]...), nil
}

func (d *fakeDevice) Stop(pids []int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = append(d.stopped, pids...)
	return nil
}

func (d *fakeDevice) Continue(pids []int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.continued = append(d.continued, pids...)
	return nil
}

func (d *fakeDevice) Tools(_ context.Context, dir string) ([]int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int(nil), d.tools[dir]...), nil
}

// Memory gives each process memory MB, or 1 MB when memory is not set.
func (d *fakeDevice) Memory(_ context.Context, pids []int) (uint64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var total uint64
	for _, pid := range pids {
		total += max(d.memory[pid], 1<<20)
	}
	return total, nil
}

func (d *fakeDevice) Kill(pids []int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.killed = append(d.killed, pids...)
	return nil
}

type fakeCloser struct {
	mu     sync.Mutex
	closed []string
}

func (c *fakeCloser) Close(_ context.Context, sessionID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = append(c.closed, sessionID)
	return nil
}

type fakeWaker struct {
	lines []string
}

func (w *fakeWaker) Deliver(_ context.Context, key domain.IssueKey, line string) error {
	w.lines = append(w.lines, fmt.Sprintf("%s: %s", key, line))
	return nil
}

// fakeTestSlot is the device test slot.
type fakeTestSlot struct {
	mu   sync.Mutex
	slot domain.TestSlot
	held bool
}

func (t *fakeTestSlot) Current() (domain.TestSlot, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.slot, t.held, nil
}

func (t *fakeTestSlot) set(held bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.slot, t.held = domain.TestSlot{Workspace: "acme", Repo: "widgets-app"}, held
}

// fakeProjects are the project priorities and the memory figures; a stored figure counts at once.
type fakeProjects struct {
	mu       sync.Mutex
	projects map[string]config.ProjectLoad
	figures  map[string]map[domain.MemoryKind]int
	stored   []string
}

func (p *fakeProjects) Project(channel string) (config.ProjectLoad, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	load, ok := p.projects[channel]
	return load, ok
}

func (p *fakeProjects) Figure(repo string, kind domain.MemoryKind) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.figures[repo][kind]
}

func (p *fakeProjects) Store(repo string, kind domain.MemoryKind, mb int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.figures[repo] == nil {
		p.figures[repo] = map[domain.MemoryKind]int{}
	}
	p.figures[repo][kind] = mb
	p.stored = append(p.stored, fmt.Sprintf("%s %s %d", repo, kind, mb))
	return nil
}

func (p *fakeProjects) set(repo string, kind domain.MemoryKind, mb int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.figures[repo] == nil {
		p.figures[repo] = map[domain.MemoryKind]int{}
	}
	p.figures[repo][kind] = mb
}

type ResourceTestSuite struct {
	statusBase
	device *fakeDevice
	waker  *fakeWaker
	tests  *fakeTestSlot
	steps  *socket.Steps
	messages unanswered
	closer   *fakeCloser
	projects *fakeProjects
	watch    *usecase.ResourceWatch
}

func TestResourceTestSuite(t *testing.T) {
	suite.Run(t, new(ResourceTestSuite))
}

func (s *ResourceTestSuite) SetupTest() {
	s.messages.Store(0)
	s.statusBase.SetupTest()
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))
	s.device = &fakeDevice{sample: calmDevice, pids: map[string][]int{}, tools: map[string][]int{}}
	s.waker = &fakeWaker{}
	s.tests = &fakeTestSlot{}
	s.steps = socket.NewSteps()
	s.closer = &fakeCloser{}
	s.projects = &fakeProjects{
		projects: map[string]config.ProjectLoad{
			"widgets": {Repos: []string{widgetsRepo}},
			"gadgets": {Priority: domain.ProjectHighest, Repos: []string{gadgetsRepo}},
		},
		figures: map[string]map[domain.MemoryKind]int{},
	}
	for i, key := range []domain.IssueKey{oldRunKey, midRunKey, newRunKey} {
		s.Clock.Advance(time.Minute)
		_, err := s.runs.Create(s.Ctx, domain.Run{
			IssueKey: key, Product: "widgets", ChannelID: statusChannelID, RequestTS: fmt.Sprintf("1.%d", i),
			ThreadTS: statusThreadTS, Phase: "implementing",
		}, s.Clock.Now())
		s.Require().NoError(err)
		base := fmt.Sprintf("/runs/%s", key)
		s.Require().NoError(s.runs.SetSession(s.Ctx, key, fmt.Sprintf("sess-%s", key), base, s.Clock.Now()))
		s.device.pids[base] = []int{100*(i+1) + 1, 100*(i+1) + 2}
	}
	s.watch = usecase.NewResourceWatch(usecase.ResourceWatchData{
		Limits:      testLimits,
		ResumeTicks: 2,
		Tick:        time.Minute,
		MeterTick:   time.Second,
		Projects:    s.projects,
		Sampler:     s.device,
		Processes:   s.device,
		Runs:        s.runs,
		Waker:       s.waker,
		Tests:       s.tests,
		Steps:       s.steps,
		Sessions:    s.closer,
		Guard:       s.newAsk(),
		Now:         s.Clock.Now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			s.Clock.Advance(d)
			return ctx.Err()
		},
	})
}

func (s *ResourceTestSuite) tick(sample domain.Resources) {
	s.device.sample = sample
	s.Require().NoError(s.watch.Tick(s.Ctx))
}

func (s *ResourceTestSuite) pauses() map[domain.IssueKey]domain.Pause {
	out := map[domain.IssueKey]domain.Pause{}
	for _, key := range []domain.IssueKey{oldRunKey, midRunKey, newRunKey} {
		run, err := s.runs.FindByKey(s.Ctx, key)
		s.Require().NoError(err)
		out[key] = run.Pause
	}
	return out
}

func (s *ResourceTestSuite) TestABusyDevicePausesTheNewestRunsOneATickAndNeverTheOldest() {
	s.tick(busyDevice)
	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseStep}, s.pauses())

	s.tick(busyDevice)
	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: domain.PauseStep, newRunKey: domain.PauseStep}, s.pauses())
	s.Empty(s.device.stopped)
	s.Empty(s.texts(), "a pause posts nothing to the thread")
}

func (s *ResourceTestSuite) TestCriticalMemoryFreezesTheProcessesOfTheNewestRun() {
	s.tick(criticalDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseFrozen}, s.pauses())
	s.Equal([]int{301, 302}, s.device.stopped)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal([]int{301, 302}, run.PausedPIDs)
}

func (s *ResourceTestSuite) TestCriticalMemoryFreezesARunThatAlreadyWaitsAtItsNextStep() {
	s.tick(busyDevice)
	s.tick(criticalDevice)

	s.Equal(domain.PauseFrozen, s.pauses()[newRunKey])
	s.Equal(domain.PauseNone, s.pauses()[midRunKey], "one run per tick")
}

func (s *ResourceTestSuite) TestACalmDeviceResumesTheOldestPausedRunAfterTheCalmTicks() {
	s.tick(busyDevice)
	s.tick(busyDevice)

	s.tick(calmDevice)
	s.Equal(domain.PauseStep, s.pauses()[midRunKey], "one calm tick is not enough")
	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseStep}, s.pauses())
	s.Empty(s.waker.lines, "the run never hit its pause, so its session still works")
}

func (s *ResourceTestSuite) TestAMidDeviceNeitherPausesNorResumes() {
	s.tick(busyDevice)
	for range 5 {
		s.tick(midDevice)
	}

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseStep}, s.pauses())
}

func (s *ResourceTestSuite) TestAResumedRunWhoseStepWasRefusedGetsTheResumeLine() {
	s.tick(busyDevice)
	guarded := socket.PauseGuard(s.runs, s.newAsk(), s.Clock.Now, func(context.Context, socket.Request) socket.Response {
		return socket.Response{Output: "gate ran"}
	})
	resp := guarded(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(newRunKey)})
	s.Equal(socket.CodePaused, resp.Code)

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestAFrozenRunGoesOnWithAllItsProcesses() {
	s.tick(criticalDevice)
	s.device.pids["/runs/ACM-3"] = append(s.device.pids["/runs/ACM-3"], 303)

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.ElementsMatch([]int{301, 302, 303}, s.device.continued)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestTheNextOldestRunGoesOnAtOnceWhenTheOldestEnds() {
	s.tick(busyDevice)
	s.tick(busyDevice)
	s.Require().NoError(s.runs.End(s.Ctx, oldRunKey, s.Clock.Now()))

	s.tick(busyDevice)

	s.Equal(domain.PauseNone, s.pauses()[midRunKey])
	s.Equal(domain.PauseStep, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestARunThatEndsWhileFrozenGetsItsProcessesBack() {
	s.tick(criticalDevice)
	s.Require().NoError(s.runs.End(s.Ctx, newRunKey, s.Clock.Now()))

	s.tick(criticalDevice)

	s.ElementsMatch([]int{301, 302}, s.device.continued)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestRunsInAPRNeverPause() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "pr", s.Clock.Now()))

	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: domain.PauseStep, newRunKey: ""}, s.pauses())
}

func (s *ResourceTestSuite) TestTheEndOfTheWatchLetsEveryFrozenRunGoOnToItsNextStep() {
	s.tick(criticalDevice)
	ctx, cancel := context.WithCancel(s.Ctx)
	cancel()

	s.Require().ErrorIs(s.watch.Run(ctx), context.Canceled)

	s.ElementsMatch([]int{301, 302}, s.device.continued)
	s.Equal(domain.PauseStep, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestThePauseGuardLetsOtherVerbsAndPhasesThrough() {
	s.tick(busyDevice)
	ran := 0
	guarded := socket.PauseGuard(s.runs, s.newAsk(), s.Clock.Now, func(context.Context, socket.Request) socket.Response {
		ran++
		return socket.Response{}
	})

	for _, req := range []socket.Request{
		{Verb: socket.VerbStatus, Key: string(newRunKey), Phase: "blocked"},
		{Verb: socket.VerbGate, Key: string(oldRunKey)},
	} {
		s.Equal(socket.CodeOK, guarded(s.Ctx, req).Code)
	}
	resp := guarded(s.Ctx, socket.Request{Verb: socket.VerbStatus, Key: string(newRunKey), Phase: "qa"})

	s.Equal(2, ran)
	s.Equal(socket.CodePaused, resp.Code)
	s.True(strings.Contains(resp.Error, "End the turn now"))
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.True(run.PauseHit)
}

func (s *ResourceTestSuite) TestTheRunsListShowsTheProjectPriorityAndThePause() {
	s.tick(busyDevice)

	resp := socket.NewRunsHandler(repository.NewRun(s.DB), s.projects)(s.Ctx, socket.Request{Verb: socket.VerbRuns})

	s.Contains(resp.Output, "ACM-3\timplementing\twidgets\tnormal\tpaused (step)\n")
	s.Contains(resp.Output, "ACM-1\timplementing\twidgets\tnormal\n")
}

// lane wraps handler in the QA lane of the watch.
func (s *ResourceTestSuite) lane(handler socket.HandlerFunc) socket.HandlerFunc {
	return socket.QALane(s.watch, s.steps, s.runs, s.newAsk(), s.Clock.Now, handler)
}

// runningGate starts a gate of key that runs until it is stopped, and returns its answer.
func (s *ResourceTestSuite) runningGate(key domain.IssueKey) <-chan socket.Response {
	started := make(chan struct{})
	answer := make(chan socket.Response, 1)
	gate := s.lane(func(ctx context.Context, _ socket.Request) socket.Response {
		// the running gate uses its QA memory, as a real one does
		mb := s.projects.Figure(widgetsRepo, domain.MemoryQA)
		if mb == 0 {
			mb = 1024
		}
		s.device.use(key, uint64(mb)<<20)
		defer s.device.use(key, 0)
		close(started)
		<-ctx.Done()
		return socket.Response{Code: socket.CodeError, Error: "gate stopped"}
	})
	go func() { answer <- gate(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(key)}) }()
	select {
	case <-started:
	case resp := <-answer:
		s.FailNow("the gate did not start", resp.Error)
	}
	return answer
}

func (s *ResourceTestSuite) enterQA(key domain.IssueKey) socket.Response {
	return s.lane(func(ctx context.Context, req socket.Request) socket.Response {
		s.Require().NoError(s.runs.SetPhase(ctx, domain.IssueKey(req.Key), "qa", s.Clock.Now()))
		return socket.Response{}
	})(s.Ctx, socket.Request{Verb: socket.VerbStatus, Key: string(key), Phase: "qa"})
}

func (s *ResourceTestSuite) setProduct(key domain.IssueKey, product string) {
	_, err := s.DB.ExecContext(s.Ctx, `UPDATE run SET product = ? WHERE issue_key = ?`, product, key)
	s.Require().NoError(err)
}

func (s *ResourceTestSuite) TestLightRunsEnterQASideBySide() {
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)

	for _, key := range []domain.IssueKey{newRunKey, oldRunKey, midRunKey} {
		s.Equal(socket.CodeOK, s.enterQA(key).Code)
	}
	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: ""}, s.pauses())
}

func (s *ResourceTestSuite) TestAHeavyRunWaitsWithItsSessionOpenWhileTheMemoryIsShort() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	resp := s.enterQA(oldRunKey)
	s.tick(calmDevice)

	s.Equal(socket.CodePaused, resp.Code)
	s.Contains(resp.Error, "it needs 3000 MB")
	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseLane, midRunKey: "", newRunKey: ""}, s.pauses())
	s.Empty(s.closer.closed)
	s.Empty(s.device.killed)
}

func (s *ResourceTestSuite) TestARunWithNoFigureRunsBesideAnotherWhenTheMemoryCoversIt() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodeOK, s.enterQA(midRunKey).Code)
}

func (s *ResourceTestSuite) TestAMeasuredRunIsNeverHeldBackByAnUnmeasuredOne() {
	s.setProduct(newRunKey, "gadgets")
	s.projects.set(gadgetsRepo, domain.MemoryQA, lightQA)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)

	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	select {
	case resp := <-gate:
		s.Fail("the gate stopped", resp.Error)
	default:
	}
}

func (s *ResourceTestSuite) TestARunWithNoFigureWaitsWhenItsEstimateDoesNotFit() {
	s.device.sample = midDevice
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	resp := s.enterQA(oldRunKey)

	s.Equal(socket.CodePaused, resp.Code)
	s.Contains(resp.Error, "it needs 1024 MB")
}

func (s *ResourceTestSuite) TestAQAStepAloneOnABusyDeviceStillStarts() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.device.sample = midDevice

	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestPlanningAndImplementingGoOnBesideQA() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "planning", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: ""}, s.pauses())
}

func (s *ResourceTestSuite) TestARedProofWaitsWhileAHeavyRunIsInQA() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	resp := s.lane(func(context.Context, socket.Request) socket.Response {
		return socket.Response{Output: "red ran"}
	})(s.Ctx, socket.Request{Verb: socket.VerbRed, Key: string(oldRunKey)})

	s.Equal(socket.CodePaused, resp.Code)
	s.Equal(domain.PauseLane, s.pauses()[oldRunKey])
}

func (s *ResourceTestSuite) TestRunsAlreadyInQAAllGoOn() {
	for _, key := range []domain.IssueKey{oldRunKey, midRunKey, newRunKey} {
		s.Require().NoError(s.runs.SetPhase(s.Ctx, key, "qa", s.Clock.Now()))
	}

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: ""}, s.pauses())
	s.Empty(s.closer.closed)
}

func (s *ResourceTestSuite) TestAWaitingRunGoesOnWithTheResumeLineOnceTheMemoryIsThere() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "review", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestTheMemoryGoesToTheOldestWaitingRunAndTheNextKeepsWaiting() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(midRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, midRunKey, "review", s.Clock.Now()))

	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseLane}, s.pauses())
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestAHigherProjectGoesFirstWhenTheMemoryIsShort() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.projects.set(gadgetsRepo, domain.MemoryQA, heavyQA)
	s.setProduct(newRunKey, "gadgets")
	s.Equal(socket.CodeOK, s.enterQA(midRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code, "a run of a highest project never waits")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, midRunKey, "review", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseLane, midRunKey: "", newRunKey: ""}, s.pauses())
}

func (s *ResourceTestSuite) TestALowerProjectThatFitsBesideAHigherOneStillRuns() {
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.projects.set(gadgetsRepo, domain.MemoryQA, heavyQA)
	s.setProduct(newRunKey, "gadgets")

	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestAWaitingRunWithAHigherPriorityParksTheRunInQA() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPriority(s.Ctx, newRunKey, domain.PriorityUrgent, s.Clock.Now()))

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseParked, midRunKey: "", newRunKey: ""}, s.pauses())
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
}

func (s *ResourceTestSuite) TestAHigherPriorityParksTheLowerRunAndStopsItsRunningGate() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPriority(s.Ctx, newRunKey, domain.PriorityUrgent, s.Clock.Now()))

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseParked, midRunKey: "", newRunKey: ""}, s.pauses())
	resp := <-gate
	s.NotEqual(socket.CodeOK, resp.Code)
	s.ElementsMatch([]int{101, 102}, s.device.killed)
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
}

func (s *ResourceTestSuite) TestAnUnmeasuredLowerRunIsParkedForAHigherOne() {
	s.device.sample = midDevice
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPriority(s.Ctx, newRunKey, domain.PriorityUrgent, s.Clock.Now()))

	s.tick(midDevice)

	s.Equal(domain.PauseParked, s.pauses()[oldRunKey])
	resp := <-gate
	s.NotEqual(socket.CodeOK, resp.Code)
}

func (s *ResourceTestSuite) TestTheRunInQACannotStartANewGateWhileAHigherPriorityRunNeedsTheMemory() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPriority(s.Ctx, newRunKey, domain.PriorityHigh, s.Clock.Now()))

	resp := s.lane(func(context.Context, socket.Request) socket.Response {
		return socket.Response{Output: "gate ran"}
	})(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(oldRunKey)})
	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal(socket.CodePaused, resp.Code, resp.Output)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestAQAStepAloneStoresItsMeasuredMemory() {
	s.device.memory = map[int]uint64{101: 600 << 20, 102: 400 << 20}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.tick(calmDevice)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "review", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal([]string{"widgets-app QA 1024"}, s.projects.stored)
}

func (s *ResourceTestSuite) TestAQAStepBesideAnotherStoresItsOwnMemory() {
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.memory = map[int]uint64{101: 150 << 20, 102: 50 << 20, 301: 10 << 20, 302: 10 << 20}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.tick(calmDevice)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "review", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "review", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal([]string{"widgets-app QA 224"}, s.projects.stored)
}

func (s *ResourceTestSuite) TestAnUnmeasuredOwnersTestThatDoesNotFitParksTheQARunAndStopsItsGate() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.device.sample = midDevice
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseTest, midRunKey: "", newRunKey: ""}, s.pauses())
	s.ElementsMatch([]int{101, 102}, s.device.killed)
	resp := <-gate
	s.Equal(socket.CodePaused, resp.Code, resp.Error)
	s.Empty(s.texts(), "a QA lane wait posts nothing to the thread")
}

func (s *ResourceTestSuite) TestAMeasuredOwnersTestThatFitsLeavesTheQARunsAlone() {
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.projects.set("widgets-app", domain.MemoryTest, measuredTest)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: ""}, s.pauses())
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
}

func (s *ResourceTestSuite) TestAnUnmeasuredOwnersTestThatFitsLeavesTheQARunsAlone() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: ""}, s.pauses())
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
}

func (s *ResourceTestSuite) TestAnOwnersTestStopsARedProofOutsideQA() {
	gate := s.runningGate(newRunKey)
	s.device.sample = midDevice
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Equal(socket.CodePaused, (<-gate).Code)
	s.Equal(domain.PauseTest, s.pauses()[newRunKey])
	s.Equal([]string{"sess-ACM-3"}, s.closer.closed)
}

func (s *ResourceTestSuite) TestNoRunEntersQAWhileAnUnmeasuredOwnersTestTakesTheMemory() {
	s.device.sample = midDevice
	s.tests.set(true)

	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestARunEntersQABesideAnUnmeasuredOwnersTestWhenTheMemoryCoversBoth() {
	s.tests.set(true)

	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestTheEndOfATestGivesTheMemoryBack() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.device.sample = midDevice
	s.tests.set(true)
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	<-gate
	s.tests.set(false)

	s.tick(busyDevice)

	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestAnOwnersTestAloneStoresItsMeasuredMemory() {
	s.tests.set(true)
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: 5*gib + gib/2, Load1: 1, CPUs: 4})
	s.tests.set(false)

	s.tick(calmDevice)

	s.Equal([]string{"widgets-app test 512"}, s.projects.stored)
}

func (s *ResourceTestSuite) TestAnOwnersTestBesideAQAStepStoresItsOwnMemory() {
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.memory = map[int]uint64{101: 100 << 20}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.tick(calmDevice)
	s.tests.set(true)
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.device.memory[101] = 400 << 20
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: 6*gib - (300+512)<<20, Load1: 1, CPUs: 4})
	s.tests.set(false)

	s.tick(calmDevice)

	s.Equal([]string{"widgets-app test 512"}, s.projects.stored)
}

func (s *ResourceTestSuite) TestABusyDeviceNeverPausesTheRunInQA() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	s.tick(busyDevice)
	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseStep, midRunKey: domain.PauseStep, newRunKey: ""}, s.pauses())
}

func (s *ResourceTestSuite) TestABusyDevicePausesTheLowerProjectFirst() {
	s.setProduct(oldRunKey, "gadgets")

	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseStep}, s.pauses())
	s.setProduct(newRunKey, "gadgets")
	s.tick(busyDevice)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey], "a run of a highest project goes on first")
	s.tick(busyDevice)
	s.Equal(domain.PauseStep, s.pauses()[midRunKey])
}

// startTool makes pid a detached tool in the worktree of key.
func (s *ResourceTestSuite) startTool(key domain.IssueKey, pid int) {
	base := fmt.Sprintf("/runs/%s", key)
	s.device.pids[base] = append(s.device.pids[base], pid)
	s.device.tools[base] = append(s.device.tools[base], pid)
}

func (s *ResourceTestSuite) TestAParkedRunLeavesItsToolsAtFirst() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.startTool(oldRunKey, 199)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPriority(s.Ctx, newRunKey, domain.PriorityUrgent, s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(domain.PauseParked, s.pauses()[oldRunKey])
	s.ElementsMatch([]int{101, 102}, s.device.killed)
}

func (s *ResourceTestSuite) TestToolsEndOnceTheirRunHoldsNoQAStep() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.startTool(oldRunKey, 199)
	s.startTool(newRunKey, 399)
	s.tick(calmDevice)
	s.Equal([]int{399}, s.device.killed)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "review", s.Clock.Now()))

	s.tick(calmDevice)

	s.Contains(s.device.killed, 199)
}

func (s *ResourceTestSuite) TestAnOwnersTestThatParksEveryQAStepEndsTheTools() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.startTool(midRunKey, 299)
	s.device.sample = midDevice
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Contains(s.device.killed, 299)
}

func (s *ResourceTestSuite) TestTheEndOfATestRestoresEveryRunParkedForItAndTheWaitingRunKeepsItsSession() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(midRunKey).Code)
	s.device.sample = midDevice
	s.tests.set(true)
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.Equal(domain.PauseTest, s.pauses()[oldRunKey])
	s.tests.set(false)

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: domain.PauseLane, newRunKey: ""}, s.pauses())
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
	s.Equal([]string{"sess-ACM-1"}, s.closer.closed)
}

func (s *ResourceTestSuite) TestARestartAnswersOnlyAfterTheRunningGateEnds() {
	gate := s.runningGate(oldRunKey)
	restarted := make(chan struct{})
	answer := make(chan socket.Response, 1)
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: s.steps, Tests: s.tests, Messages: &s.messages, Workspace: "acme", Limit: time.Minute, Restart: func() { close(restarted) },
	})
	go func() { answer <- restart(s.Ctx, socket.Request{Verb: socket.VerbRestart}) }()

	select {
	case resp := <-answer:
		s.FailNow("the restart answered while a gate ran", resp.Output)
	case <-time.After(50 * time.Millisecond):
	}
	s.steps.Stop(oldRunKey)
	<-gate

	resp := <-answer
	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	<-restarted
}

func (s *ResourceTestSuite) TestARestartIsRefusedWhileTheOwnerTestsTheApp() {
	s.tests.set(true)
	restarted := false
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: s.steps, Tests: s.tests, Messages: &s.messages, Workspace: "acme", Limit: time.Minute, Restart: func() { restarted = true },
	})

	resp := restart(s.Ctx, socket.Request{Verb: socket.VerbRestart})

	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "the owner tests widgets-app")
	s.False(restarted, "a restart stops the owner's test")
	s.tests.set(false)
	s.Equal(socket.CodeOK, restart(s.Ctx, socket.Request{Verb: socket.VerbRestart}).Code)
	s.True(restarted)
}

func (s *ResourceTestSuite) TestAGateDuringARestartIsRefusedAndDoesNotRun() {
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: s.steps, Tests: s.tests, Messages: &s.messages, Workspace: "acme", Limit: time.Minute, Restart: func() {},
	})
	s.Require().Equal(socket.CodeOK, restart(s.Ctx, socket.Request{Verb: socket.VerbRestart}).Code)

	resp := s.lane(func(context.Context, socket.Request) socket.Response {
		s.Fail("the gate ran during a restart")
		return socket.Response{}
	})(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(oldRunKey)})

	s.Equal(socket.CodePaused, resp.Code)
	s.Contains(resp.Error, "the service restarts")
}

func (s *ResourceTestSuite) TestARestartThatWaitsTooLongIsCalledOffAndResumesTheRefusedRuns() {
	gate := s.runningGate(oldRunKey)
	resumed := make(chan []domain.IssueKey, 1)
	s.steps.OnCalledOff(func(keys []domain.IssueKey) { resumed <- keys })
	restarted := false
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: s.steps, Tests: s.tests, Messages: &s.messages, Workspace: "acme", Limit: 200*time.Millisecond, Restart: func() { restarted = true },
	})
	answer := make(chan socket.Response, 1)
	go func() { answer <- restart(s.Ctx, socket.Request{Verb: socket.VerbRestart}) }()
	s.Eventually(func() bool {
		resp := s.lane(func(context.Context, socket.Request) socket.Response { return socket.Response{} })(
			s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(newRunKey)})
		return resp.Code == socket.CodePaused && strings.Contains(resp.Error, "the service restarts")
	}, time.Second, 10*time.Millisecond)

	resp := <-answer

	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "restart called off")
	s.False(restarted)
	s.Equal([]domain.IssueKey{newRunKey}, <-resumed)
	ran := false
	s.lane(func(context.Context, socket.Request) socket.Response { ran = true; return socket.Response{} })(
		s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(newRunKey)})
	s.True(ran, "a step starts again once the restart is called off")
	s.steps.Stop(oldRunKey)
	<-gate
}

func (s *ResourceTestSuite) TestABusyDeviceNeverPausesARunOfAHighestPriorityProject() {
	s.setPhase(oldRunKey, "qa")
	s.setProduct(newRunKey, "gadgets")

	for range 4 {
		s.tick(busyDevice)
	}

	s.Equal(domain.PauseNone, s.pauses()[newRunKey], "a highest project goes on under load")
	s.Equal(domain.PauseStep, s.pauses()[midRunKey])
}

func (s *ResourceTestSuite) TestAPausedRunOfAHighestPriorityProjectGoesOnAtOnce() {
	s.setPhase(oldRunKey, "qa")
	s.tick(busyDevice)
	s.Require().Equal(domain.PauseStep, s.pauses()[newRunKey])
	s.setProduct(newRunKey, "gadgets")

	s.tick(busyDevice)

	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) setPhase(key domain.IssueKey, phase string) {
	_, err := s.DB.ExecContext(s.Ctx, `UPDATE run SET phase = ? WHERE issue_key = ?`, phase, key)
	s.Require().NoError(err)
}

func (s *ResourceTestSuite) TestTheLaneNeverWakesARunThatItsQAStepThenRefuses() {
	// room for the owner's test and one unmeasured QA step, not for two
	tight := domain.Resources{MemTotal: 10 * gib, MemAvailable: 3*gib + 300<<20, Load1: 1, CPUs: 4}
	s.device.sample = tight
	s.projects.set("widgets-app", domain.MemoryTest, measuredTest)
	s.tests.set(true)
	s.Require().NoError(s.runs.SetPause(s.Ctx, oldRunKey, domain.PauseTest, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "qa", s.Clock.Now()))
	refused := s.enterQA(newRunKey)
	s.Require().Equal(socket.CodePaused, refused.Code, "the run parked for the test goes first")

	for range 3 {
		s.tick(tight)
		if s.pauses()[newRunKey] == domain.PauseNone {
			s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code, "a woken run must get its QA step")
			return
		}
	}
	s.Equal(domain.PauseLane, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestARunTheLaneWokeGetsItsQAStepEvenWhenTheMemoryDroppedMeanwhile() {
	tight := domain.Resources{MemTotal: 10 * gib, MemAvailable: 2*gib + 100<<20, Load1: 1, CPUs: 4}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.device.sample = tight
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "qa", s.Clock.Now()))
	s.Require().Equal(socket.CodePaused, s.enterQA(newRunKey).Code)

	s.tick(calmDevice)
	s.Require().Equal(domain.PauseNone, s.pauses()[newRunKey], "the lane wakes the run")
	s.device.sample = tight

	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code, "the woken run gets the step it was woken for")
}

func (s *ResourceTestSuite) TestARunningQAStepIsNotCountedTwiceAgainstTheFreeMemory() {
	// the gate's 1 GiB is already out of the available memory; what is left covers one more step, not two
	tight := domain.Resources{MemTotal: 10 * gib, MemAvailable: 3*gib + 400<<20, Load1: 1, CPUs: 4}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	defer func() { s.steps.Stop(oldRunKey); <-gate }()
	s.device.sample = tight
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "qa", s.Clock.Now()))

	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code, "the free memory covers the step")
}

func (s *ResourceTestSuite) TestARunOfAHighestProjectNeverWaitsForTheLane() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: gib + 300<<20, Load1: 1, CPUs: 4}
	s.setProduct(newRunKey, "gadgets")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "qa", s.Clock.Now()))

	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
}

// unanswered counts the owner messages that a restart would lose.
type unanswered struct{ atomic.Int32 }

func (u *unanswered) Unanswered() int { return int(u.Load()) }

func (s *ResourceTestSuite) TestRestart_WaitsForTheOwnersMessagesThatItWouldLose() {
	s.messages.Store(1)
	restarted := make(chan struct{})
	answer := make(chan socket.Response, 1)
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: s.steps, Tests: s.tests, Messages: &s.messages, Workspace: "acme", Limit: time.Minute, Restart: func() { close(restarted) },
	})
	go func() { answer <- restart(s.Ctx, socket.Request{Verb: socket.VerbRestart}) }()

	select {
	case resp := <-answer:
		s.FailNow("the restart answered while a message waited", resp.Output)
	case <-time.After(300 * time.Millisecond):
	}
	s.messages.Store(0)
	s.Equal(socket.CodeOK, (<-answer).Code)
	<-restarted
}

func (s *ResourceTestSuite) TestRestart_IsCalledOffWhenAMessageStaysUnanswered() {
	s.messages.Store(2)
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: s.steps, Tests: s.tests, Messages: &s.messages, Workspace: "acme", Limit: 200 * time.Millisecond, Restart: func() { s.Fail("restarted") },
	})

	resp := restart(s.Ctx, socket.Request{Verb: socket.VerbRestart})

	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "2 owner message(s)")
}
