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
	stopped   []int
	continued []int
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

type fakeWaker struct {
	lines []string
}

func (w *fakeWaker) Deliver(_ context.Context, key domain.IssueKey, line string) error {
	w.lines = append(w.lines, fmt.Sprintf("%s: %s", key, line))
	return nil
}

type ResourceTestSuite struct {
	statusBase
	device *fakeDevice
	waker  *fakeWaker
	watch  *usecase.ResourceWatch
}

func TestResourceTestSuite(t *testing.T) {
	suite.Run(t, new(ResourceTestSuite))
}

func (s *ResourceTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))
	s.device = &fakeDevice{sample: calmDevice, pids: map[string][]int{}}
	s.waker = &fakeWaker{}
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
