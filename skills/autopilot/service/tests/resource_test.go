package tests

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	oldRunKey = domain.IssueKey("ACM-1")
	midRunKey = domain.IssueKey("ACM-2")
	newRunKey = domain.IssueKey("ACM-3")
)

var (
	calmDevice     = domain.Resources{MemTotal: 100, MemAvailable: 60, Load1: 1, CPUs: 4}
	midDevice      = domain.Resources{MemTotal: 100, MemAvailable: 20, Load1: 1, CPUs: 4}
	busyDevice     = domain.Resources{MemTotal: 100, MemAvailable: 60, Load1: 8, CPUs: 4}
	criticalDevice = domain.Resources{MemTotal: 100, MemAvailable: 3, Load1: 1, CPUs: 4}
	testLimits     = domain.ResourceLimits{
		MemoryCriticalPercent: 5, MemoryHighPercent: 12, MemoryResumePercent: 25, LoadHigh: 1.5, LoadResume: 0.9,
	}
)

// fakeDevice is the sampler and the process table of the device.
type fakeDevice struct {
	mu        sync.Mutex
	sample    domain.Resources
	pids      map[string][]int
	tools     map[string][]int
	stopped   []int
	continued []int
	killed    []int
}

func (d *fakeDevice) Sample(context.Context) (domain.Resources, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sample, nil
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

type ResourceTestSuite struct {
	statusBase
	device *fakeDevice
	waker  *fakeWaker
	tests  *fakeTestSlot
	steps  *socket.Steps
	closer *fakeCloser
	watch  *usecase.ResourceWatch
}

func TestResourceTestSuite(t *testing.T) {
	suite.Run(t, new(ResourceTestSuite))
}

func (s *ResourceTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))
	s.device = &fakeDevice{sample: calmDevice, pids: map[string][]int{}, tools: map[string][]int{}}
	s.waker = &fakeWaker{}
	s.tests = &fakeTestSlot{}
	s.steps = socket.NewSteps()
	s.closer = &fakeCloser{}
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
		Sampler:     s.device,
		Processes:   s.device,
		Runs:        s.runs,
		Slack:       slackpost.NewPoster(s.slack.API()),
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
	s.Len(s.texts(), 2)
	s.Contains(s.texts()[0], "ACM-3 pauses after its current step")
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

func (s *ResourceTestSuite) TestTheRunsListShowsThePause() {
	s.tick(busyDevice)

	resp := socket.NewRunsHandler(repository.NewRun(s.DB))(s.Ctx, socket.Request{Verb: socket.VerbRuns})

	s.Contains(resp.Output, "ACM-3\timplementing\twidgets\tpaused (step)\n")
	s.Contains(resp.Output, "ACM-1\timplementing\twidgets\n")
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

func (s *ResourceTestSuite) TestOnlyOneRunEntersQA() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	resp := s.enterQA(oldRunKey)

	s.Equal(socket.CodePaused, resp.Code)
	s.Contains(resp.Error, "ACM-3 is in QA")
	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseLane, midRunKey: "", newRunKey: ""}, s.pauses())
}

func (s *ResourceTestSuite) TestPlanningAndImplementingGoOnBesideQA() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "planning", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: ""}, s.pauses())
}

func (s *ResourceTestSuite) TestARedProofWaitsWhileAnotherRunIsInQA() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	resp := s.lane(func(context.Context, socket.Request) socket.Response {
		return socket.Response{Output: "red ran"}
	})(s.Ctx, socket.Request{Verb: socket.VerbRed, Key: string(oldRunKey)})

	s.Equal(socket.CodePaused, resp.Code)
	s.Equal(domain.PauseLane, s.pauses()[oldRunKey])
}

func (s *ResourceTestSuite) TestRunsAlreadyInQAKeepOnlyTheOldestAndParkTheRest() {
	for _, key := range []domain.IssueKey{oldRunKey, midRunKey, newRunKey} {
		s.Require().NoError(s.runs.SetPhase(s.Ctx, key, "qa", s.Clock.Now()))
	}

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: domain.PauseParked, newRunKey: domain.PauseParked}, s.pauses())
	s.ElementsMatch([]int{201, 202, 301, 302}, s.device.killed)
	s.ElementsMatch([]string{"sess-ACM-2", "sess-ACM-3"}, s.closer.closed)
}

func (s *ResourceTestSuite) TestARefusedRunParksWhileTheLaneStaysTaken() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)

	s.tick(calmDevice)

	s.Equal(domain.PauseParked, s.pauses()[oldRunKey])
	s.Equal([]string{"sess-ACM-1"}, s.closer.closed)
}

func (s *ResourceTestSuite) TestAParkedRunStartsAgainWithTheResumeLineWhenTheLaneIsFree() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.tick(calmDevice)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "review", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestTheLaneGoesToTheOldestWaitingRunWhenQAEnds() {
	s.Equal(socket.CodeOK, s.enterQA(midRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, midRunKey, "review", s.Clock.Now()))

	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseLane}, s.pauses())
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestAWaitingRunWithAHigherPriorityTakesTheLaneFromTheRunInQA() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPriority(s.Ctx, newRunKey, domain.PriorityUrgent, s.Clock.Now()))

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseParked, midRunKey: "", newRunKey: ""}, s.pauses())
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
}

func (s *ResourceTestSuite) TestAHigherPriorityWaitsForTheRunningGateOfTheRunInQA() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPriority(s.Ctx, newRunKey, domain.PriorityUrgent, s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseParked}, s.pauses())
	select {
	case resp := <-gate:
		s.Fail("the gate stopped", resp.Error)
	default:
	}
}

func (s *ResourceTestSuite) TestAnOwnersTestFreezesTheQARunAndStopsItsGate() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseTest, midRunKey: "", newRunKey: ""}, s.pauses())
	s.ElementsMatch([]int{101, 102}, s.device.killed)
	resp := <-gate
	s.Equal(socket.CodePaused, resp.Code, resp.Error)
	s.Contains(s.texts(), "⏸️ ACM-1 waits for the QA lane: the owner tests widgets-app on the device. Its session is closed to free the memory, and it starts again when the test ends.")
}

func (s *ResourceTestSuite) TestAnOwnersTestStopsARedProofOutsideQA() {
	gate := s.runningGate(newRunKey)
	s.tests.set(true)

	s.tick(calmDevice)

	s.Equal(socket.CodePaused, (<-gate).Code)
	s.Equal(domain.PauseTest, s.pauses()[newRunKey])
	s.Equal([]string{"sess-ACM-3"}, s.closer.closed)
}

func (s *ResourceTestSuite) TestNoRunEntersQAWhileTheOwnerTests() {
	s.tests.set(true)

	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestTheEndOfATestGivesTheLaneBack() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.tests.set(true)
	s.tick(calmDevice)
	<-gate
	s.tests.set(false)

	s.tick(busyDevice)

	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestABusyDeviceNeverPausesTheRunInQA() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	s.tick(busyDevice)
	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseStep, midRunKey: domain.PauseStep, newRunKey: ""}, s.pauses())
}

// startTool makes pid a detached tool in the worktree of key.
func (s *ResourceTestSuite) startTool(key domain.IssueKey, pid int) {
	base := fmt.Sprintf("/runs/%s", key)
	s.device.pids[base] = append(s.device.pids[base], pid)
	s.device.tools[base] = append(s.device.tools[base], pid)
}

func (s *ResourceTestSuite) TestAParkedRunLeavesItsToolsToTheLaneHolder() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "qa", s.Clock.Now()))
	s.startTool(newRunKey, 399)

	s.tick(calmDevice)

	s.Equal(domain.PauseParked, s.pauses()[newRunKey])
	s.ElementsMatch([]int{301, 302}, s.device.killed)
}

func (s *ResourceTestSuite) TestToolsEndWhenNoQAStepNeedsThem() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.startTool(oldRunKey, 199)
	s.startTool(newRunKey, 399)
	s.tick(calmDevice)
	s.Empty(s.device.killed)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "review", s.Clock.Now()))

	s.tick(calmDevice)

	s.ElementsMatch([]int{199, 399}, s.device.killed)
}

func (s *ResourceTestSuite) TestAnOwnersTestEndsTheTools() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.startTool(midRunKey, 299)
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Contains(s.device.killed, 299)
}

func (s *ResourceTestSuite) TestTheEndOfATestRestoresEveryRunParkedForItButNotTheQueue() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(midRunKey).Code)
	s.tick(calmDevice)
	s.tests.set(true)
	s.tick(calmDevice)
	s.Equal(domain.PauseTest, s.pauses()[oldRunKey])
	s.tests.set(false)

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: domain.PauseParked, newRunKey: ""}, s.pauses())
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestARestartAnswersOnlyAfterTheRunningGateEnds() {
	gate := s.runningGate(oldRunKey)
	restarted := make(chan struct{})
	answer := make(chan socket.Response, 1)
	restart := socket.NewRestartHandler(s.steps, func() { close(restarted) })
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

func (s *ResourceTestSuite) TestAGateDuringARestartIsRefusedAndDoesNotRun() {
	restart := socket.NewRestartHandler(s.steps, func() {})
	s.Require().Equal(socket.CodeOK, restart(s.Ctx, socket.Request{Verb: socket.VerbRestart}).Code)

	resp := s.lane(func(context.Context, socket.Request) socket.Response {
		s.Fail("the gate ran during a restart")
		return socket.Response{}
	})(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(oldRunKey)})

	s.Equal(socket.CodePaused, resp.Code)
	s.Contains(resp.Error, "the service restarts")
}
