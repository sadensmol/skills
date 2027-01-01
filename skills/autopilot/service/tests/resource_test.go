package tests

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/cli"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/proc"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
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
	testCheckoutDir = "/tests/widgets-app"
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
	samples   []domain.Resources
	pids      map[string][]int
	tools     map[string][]int
	execution map[string][]int
	stopped   []int
	continued []int
	killed    []int
	memoryErr error
	underErr error
	releaseOnKill bool
	// inUse is the memory in bytes of each running gate: it is out of the available memory, as on a real device
	inUse map[domain.IssueKey]uint64
}

func (d *fakeDevice) Sample(context.Context) (domain.Resources, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.samples) > 0 {
		d.sample, d.samples = d.samples[0], d.samples[1:]
	}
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
	return append([]int(nil), d.pids[dir]...), d.underErr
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

func (d *fakeDevice) Execution(_ context.Context, dir string) ([]int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append(append([]int(nil), d.tools[dir]...), d.execution[dir]...), nil
}

// Memory gives each process memory MB, or 1 MB when memory is not set.
func (d *fakeDevice) Memory(_ context.Context, pids []int) (uint64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.memoryErr != nil {
		return 0, d.memoryErr
	}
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
	if d.releaseOnKill {
		seen := map[int]bool{}
		for _, pid := range pids {
			if seen[pid] { continue }
			seen[pid] = true
			d.sample.MemAvailable += max(d.memory[pid], 1<<20)
			delete(d.memory, pid)
		}
		for dir, owned := range d.pids {
			var live []int
			for _, pid := range owned {
				if !seen[pid] { live = append(live, pid) }
			}
			d.pids[dir] = live
		}
	}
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
	err error
}

func (w *fakeWaker) Deliver(_ context.Context, key domain.IssueKey, line string) error {
	if w.err != nil { return w.err }
	w.lines = append(w.lines, fmt.Sprintf("%s: %s", key, line))
	return nil
}

// fakeTestSlot is the device test slot.
type fakeTestSlot struct {
	mu   sync.Mutex
	slot domain.TestSlot
	held bool
	now time.Time
}

func (t *fakeTestSlot) Current() (domain.TestSlot, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.slot, t.held, nil
}

func (t *fakeTestSlot) set(held bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.slot, t.held = domain.TestSlot{Workspace: "acme", Repo: "widgets-app", Dir: testCheckoutDir, At: t.now}, held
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
	guard    *usecase.Ask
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
	s.tests = &fakeTestSlot{now: s.Clock.Now()}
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
			ThreadTS: statusThreadTS, Phase: "implementing", IssueCreatedAt: StartTime.AddDate(0, -1, i),
		}, s.Clock.Now())
		s.Require().NoError(err)
		base := fmt.Sprintf("/runs/%s", key)
		s.Require().NoError(s.runs.SetSession(s.Ctx, key, fmt.Sprintf("sess-%s", key), base, s.Clock.Now()))
		s.device.pids[base] = []int{100*(i+1) + 1, 100*(i+1) + 2}
	}
	s.guard = s.newAsk()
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
		Guard:       s.guard,
		Status:      s.newStatus(s.guard, 3),
		Asides:      s.runs,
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

func (s *ResourceTestSuite) schedulingRuns(runs []domain.Run) {
	for _, key := range []domain.IssueKey{oldRunKey, midRunKey, newRunKey} {
		s.Require().NoError(s.runs.End(s.Ctx, key, s.Clock.Now()))
	}
	for i, run := range runs {
		if run.Product == "" { run.Product = "widgets" }
		if run.Phase == "" { run.Phase = "implementing" }
		if run.CreatedAt.IsZero() { run.CreatedAt = s.Clock.Now().Add(time.Duration(i) * time.Minute) }
		run.ChannelID, run.RequestTS = statusChannelID, fmt.Sprintf("scheduling.%d", i)
		_, err := s.runs.Create(s.Ctx, run, run.CreatedAt)
		s.Require().NoError(err)
		s.Require().NoError(s.runs.SetPriority(s.Ctx, run.IssueKey, run.Priority, s.Clock.Now()))
		s.Require().NoError(s.runs.SetSession(s.Ctx, run.IssueKey, fmt.Sprintf("sess-%s", run.IssueKey), fmt.Sprintf("/runs/%s", run.IssueKey), s.Clock.Now()))
		if run.Pause != domain.PauseNone {
			s.Require().NoError(s.runs.SetPause(s.Ctx, run.IssueKey, run.Pause, nil, s.Clock.Now()))
			s.Require().NoError(s.runs.SetPauseHit(s.Ctx, run.IssueKey, s.Clock.Now()))
		}
	}
}

func (s *ResourceTestSuite) TestSchedulingDoesNotBoostQAOverOlderAvailableWork() {
	for _, phase := range []domain.Phase{"implementing", "review", "planning"} {
		s.Run(string(phase), func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.setPhase(oldRunKey, string(phase))
			child.Require().Equal(socket.CodeOK, child.enterQA(newRunKey).Code)

			child.tick(busyDevice)

			child.Equal(domain.PauseStep, child.pauses()[newRunKey])
			child.Equal(domain.PauseNone, child.pauses()[oldRunKey])
			child.Equal(domain.PauseNone, child.pauses()[midRunKey])
		})
	}
}

func (s *ResourceTestSuite) TestSchedulingTrackerDateOverridesKeysAndRunLifecycle() {
	const older, newer = domain.IssueKey("ACM-900"), domain.IssueKey("ACM-10")
	oldDate, newDate := StartTime.AddDate(0, -2, 0), StartTime.AddDate(0, -1, 0)
	s.schedulingRuns([]domain.Run{
		{IssueKey: newer, Phase: "qa", IssueCreatedAt: newDate},
		{IssueKey: older, IssueCreatedAt: oldDate},
	})
	s.Clock.Advance(24 * time.Hour)
	s.Require().NoError(s.runs.SetSession(s.Ctx, older, "same-conversation-restarted", "/runs/ACM-900", s.Clock.Now()))
	s.Require().NoError(s.newStatus(s.guard, 3).Move(s.Ctx, older, "review"))

	s.tick(busyDevice)

	old, err := s.runs.FindByKey(s.Ctx, older)
	s.Require().NoError(err)
	newerRun, err := s.runs.FindByKey(s.Ctx, newer)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, old.Pause)
	s.Equal(domain.PauseStep, newerRun.Pause)
	s.True(old.IssueCreatedAt.Equal(oldDate))
	s.True(newerRun.IssueCreatedAt.Equal(newDate))
	s.True(old.CreatedAt.After(newerRun.CreatedAt), "run start must disagree with tracker age")
	s.Equal("same-conversation-restarted", old.SessionID)
}

func (s *ResourceTestSuite) TestSchedulingKnownTrackerDatesPrecedeUnknownPeers() {
	const dated, unknown = domain.IssueKey("ACM-900"), domain.IssueKey("ACM-10")
	date := StartTime.AddDate(0, -1, 0)
	s.schedulingRuns([]domain.Run{{IssueKey: unknown}, {IssueKey: dated, IssueCreatedAt: date}})

	s.tick(busyDevice)

	run, err := s.runs.FindByKey(s.Ctx, dated)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, run.Pause)
	s.True(run.IssueCreatedAt.Equal(date))
	run, err = s.runs.FindByKey(s.Ctx, unknown)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
	s.True(run.IssueCreatedAt.IsZero(), "scheduling must not manufacture missing tracker metadata")
}

func (s *ResourceTestSuite) TestSchedulingEqualOrUnknownTrackerDatesUseOnlyKeyFallback() {
	for _, known := range []bool{false, true} {
		s.Run(fmt.Sprintf("known dates %t", known), func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			var date time.Time
			if known { date = StartTime.AddDate(0, -1, 0) }
			child.schedulingRuns([]domain.Run{
				{IssueKey: "ACM-99", Phase: "qa", IssueCreatedAt: date},
				{IssueKey: "ACM-100", IssueCreatedAt: date},
			})

			child.tick(busyDevice)

			first, err := child.runs.FindByKey(child.Ctx, "ACM-100")
			child.Require().NoError(err)
			second, err := child.runs.FindByKey(child.Ctx, "ACM-99")
			child.Require().NoError(err)
			child.Equal(domain.PauseNone, first.Pause, "key order is only a deterministic tie-break, not issue age")
			child.Equal(domain.PauseStep, second.Pause)
			child.True(first.IssueCreatedAt.Equal(date))
			child.True(second.IssueCreatedAt.Equal(date))
		})
	}
}

func (s *ResourceTestSuite) TestSchedulingQAAdmissionUsesTrackerDatesAcrossPrefixes() {
	const older, newer = domain.IssueKey("OTHER-900"), domain.IssueKey("ACM-10")
	s.schedulingRuns([]domain.Run{
		{IssueKey: newer, Phase: "qa", Pause: domain.PauseLane, IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
		{IssueKey: older, Phase: "qa", Pause: domain.PauseLane, IssueCreatedAt: StartTime.AddDate(0, -2, 0)},
	})
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)

	s.tick(calmDevice)

	s.Equal([]string{"OTHER-900: autopilot resumed OTHER-900: continue the run"}, s.waker.lines)
	run, err := s.runs.FindByKey(s.Ctx, newer)
	s.Require().NoError(err)
	s.Equal(domain.PauseLane, run.Pause)
	s.Equal(socket.CodeOK, s.enterQA(older).Code)
}

func (s *ResourceTestSuite) TestSchedulingTrackerAgeSurvivesLateStartAndSessionRestart() {
	const older, newer = domain.IssueKey("ACM-99"), domain.IssueKey("ACM-100")
	s.schedulingRuns([]domain.Run{
		{IssueKey: newer, IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
		{IssueKey: older, Phase: "review", IssueCreatedAt: StartTime.AddDate(0, -2, 0)},
	})
	s.Clock.Advance(time.Hour)
	s.Require().NoError(s.runs.SetSession(s.Ctx, older, "resumed-session", "/runs/ACM-99", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, older, "implementing", s.Clock.Now()))

	s.tick(busyDevice)

	old, err := s.runs.FindByKey(s.Ctx, older)
	s.Require().NoError(err)
	newerRun, err := s.runs.FindByKey(s.Ctx, newer)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, old.Pause)
	s.Equal(domain.PauseStep, newerRun.Pause)
	s.Equal("resumed-session", old.SessionID)
}

func (s *ResourceTestSuite) TestSchedulingConfiguredPriorityPrecedesAgeAndPhase() {
	for _, kind := range []string{"project", "issue", "none last"} {
		s.Run(kind, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.setPhase(oldRunKey, "qa")
			switch kind {
			case "project":
				child.projects.projects["gadgets"] = config.ProjectLoad{Priority: domain.ProjectHigh, Repos: []string{gadgetsRepo}}
				child.setProduct(newRunKey, "gadgets")
				child.Require().NoError(child.runs.SetPriority(child.Ctx, oldRunKey, domain.PriorityUrgent, child.Clock.Now()))
			case "issue":
				child.Require().NoError(child.runs.SetPriority(child.Ctx, newRunKey, domain.PriorityUrgent, child.Clock.Now()))
			case "none last":
				child.Require().NoError(child.runs.SetPriority(child.Ctx, newRunKey, domain.PriorityLow, child.Clock.Now()))
			}

			child.tick(busyDevice)
			child.tick(busyDevice)

			child.Equal(domain.PauseNone, child.pauses()[newRunKey])
			if kind == "project" {
				child.Equal(domain.PauseParked, child.pauses()[oldRunKey], "project completion now parks idle lower execution")
			} else {
				child.Equal(domain.PauseStep, child.pauses()[oldRunKey])
			}
		})
	}
}

func (s *ResourceTestSuite) TestSchedulingOwnerTestParksNewestEligibleAcrossPhases() {
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.setPhase(newRunKey, "review")
	s.device.memory = map[int]uint64{301: 400 << 20, 302: 100 << 20}
	s.device.releaseOnKill = true
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1410 << 20, CPUs: 4}
	s.ownerTest()

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.Equal(domain.PauseTest, s.pauses()[newRunKey])
	s.Equal([]string{"sess-ACM-3"}, s.closer.closed)
	s.ElementsMatch([]int{301, 302}, s.device.killed)
}

func (s *ResourceTestSuite) TestSchedulingOwnerTestVictimUsesTrackerDateNotIssueNumber() {
	const older, newer = domain.IssueKey("ACM-900"), domain.IssueKey("ACM-10")
	s.schedulingRuns([]domain.Run{
		{IssueKey: newer, Phase: "review", IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
		{IssueKey: older, Phase: "qa", IssueCreatedAt: StartTime.AddDate(0, -2, 0)},
	})
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.device.pids["/runs/ACM-10"] = []int{901}
	s.device.pids["/runs/ACM-900"] = []int{902}
	s.device.memory = map[int]uint64{901: 500 << 20, 902: 1 << 20}
	s.device.releaseOnKill = true
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1410 << 20, CPUs: 4}
	s.ownerTest()

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	run, err := s.runs.FindByKey(s.Ctx, newer)
	s.Require().NoError(err)
	s.Equal(domain.PauseTest, run.Pause)
	run, err = s.runs.FindByKey(s.Ctx, older)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, run.Pause)
	s.Equal([]string{"sess-ACM-10"}, s.closer.closed)
	s.Equal([]int{901}, s.device.killed)
}

func (s *ResourceTestSuite) TestSchedulingOldestAvailableWakeUsesTrackerCreationDate() {
	const older, newer, unavailable = domain.IssueKey("ACM-99"), domain.IssueKey("ACM-100"), domain.IssueKey("ACM-98")
	s.schedulingRuns([]domain.Run{
		{IssueKey: newer, Phase: "review", Pause: domain.PauseStep, IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
		{IssueKey: older, Pause: domain.PauseStep, IssueCreatedAt: StartTime.AddDate(0, -2, 0)},
		{IssueKey: unavailable, Phase: "blocked", Pause: domain.PauseStep, IssueCreatedAt: StartTime.AddDate(0, -3, 0)},
	})

	s.tick(busyDevice)

	s.Equal([]string{"ACM-99: autopilot resumed ACM-99: continue the run"}, s.waker.lines)
	run, err := s.runs.FindByKey(s.Ctx, unavailable)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
}

func (s *ResourceTestSuite) TestSchedulingQAAdmissionUsesTrackerDateNotRunCreation() {
	const older, newer = domain.IssueKey("ACM-99"), domain.IssueKey("ACM-100")
	s.schedulingRuns([]domain.Run{
		{IssueKey: newer, Phase: "qa", Pause: domain.PauseLane, IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
		{IssueKey: older, Phase: "qa", Pause: domain.PauseLane, IssueCreatedAt: StartTime.AddDate(0, -2, 0)},
	})
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)

	s.tick(calmDevice)

	s.Equal([]string{"ACM-99: autopilot resumed ACM-99: continue the run"}, s.waker.lines)
	run, err := s.runs.FindByKey(s.Ctx, newer)
	s.Require().NoError(err)
	s.Equal(domain.PauseLane, run.Pause)
	s.Equal(socket.CodeOK, s.enterQA(older).Code)
}

func (s *ResourceTestSuite) TestSchedulingTrackerDateAcrossPrefixesIgnoresRunStartOrder() {
	const first, second = domain.IssueKey("ACM-100"), domain.IssueKey("OTHER-1")
	s.schedulingRuns([]domain.Run{
		{IssueKey: first, IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
		{IssueKey: second, IssueCreatedAt: StartTime.AddDate(0, -2, 0)},
	})

	s.tick(busyDevice)

	run, err := s.runs.FindByKey(s.Ctx, first)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
	run, err = s.runs.FindByKey(s.Ctx, second)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, run.Pause)
}

func (s *ResourceTestSuite) TestSchedulingInterleavedPrefixesFollowTrackerDates() {
	const older, newer, other = domain.IssueKey("ACM-99"), domain.IssueKey("ACM-100"), domain.IssueKey("OTHER-1")
	s.schedulingRuns([]domain.Run{
		{IssueKey: newer, IssueCreatedAt: StartTime.AddDate(0, -2, 0)},
		{IssueKey: other, IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
		{IssueKey: older, IssueCreatedAt: StartTime.AddDate(0, -3, 0)},
	})

	s.tick(busyDevice)

	run, err := s.runs.FindByKey(s.Ctx, older)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, run.Pause)
	run, err = s.runs.FindByKey(s.Ctx, newer)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, run.Pause)
	run, err = s.runs.FindByKey(s.Ctx, other)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
}

func (s *ResourceTestSuite) TestSchedulingAgeTakesTheLaneAtASafeCheckpoint() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Require().Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal(domain.PauseParked, s.pauses()[newRunKey])
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestSchedulingAgeCannotStopABusyProof() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	gate := s.runningGate(newRunKey)
	defer func() { s.steps.Stop(newRunKey); <-gate }()
	s.Require().Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)

	for range 3 { s.tick(calmDevice) }

	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
	s.Equal(domain.PauseLane, s.pauses()[oldRunKey])
	s.Empty(s.closer.closed)
	s.Empty(s.device.killed)
	s.Equal([]domain.IssueKey{newRunKey}, s.steps.Running())
}

func (s *ResourceTestSuite) TestSchedulingHighestProjectPeersRespectAgeAndMemory() {
	s.setProduct(oldRunKey, "gadgets")
	s.setProduct(newRunKey, "gadgets")
	s.projects.set(gadgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)

	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.tick(busyDevice)
	s.Equal(domain.PauseLane, s.pauses()[newRunKey])
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
}

func (s *ResourceTestSuite) TestSchedulingHighestPressurePeersPauseAndResumeByTrackerDate() {
	const oldest, middle, newest = domain.IssueKey("ACM-99"), domain.IssueKey("ACM-100"), domain.IssueKey("ACM-101")
	s.schedulingRuns([]domain.Run{
		{IssueKey: middle, Product: "gadgets", Phase: "qa", IssueCreatedAt: StartTime.AddDate(0, -2, 0)},
		{IssueKey: newest, Product: "gadgets", Phase: "review", IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
		{IssueKey: oldest, Product: "gadgets", IssueCreatedAt: StartTime.AddDate(0, -3, 0)},
	})

	s.tick(busyDevice)
	run, err := s.runs.FindByKey(s.Ctx, newest)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
	run, err = s.runs.FindByKey(s.Ctx, middle)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, run.Pause)
	s.tick(busyDevice)
	run, err = s.runs.FindByKey(s.Ctx, middle)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
	run, err = s.runs.FindByKey(s.Ctx, oldest)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, run.Pause)
	for _, key := range []domain.IssueKey{middle, newest} {
		s.Require().NoError(s.runs.SetPauseHit(s.Ctx, key, s.Clock.Now()))
	}
	s.tick(calmDevice)
	s.Empty(s.waker.lines)
	s.tick(calmDevice)
	s.Equal([]string{"ACM-100: autopilot resumed ACM-100: continue the run"}, s.waker.lines)
	run, err = s.runs.FindByKey(s.Ctx, newest)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
	s.tick(calmDevice)
	s.tick(calmDevice)
	s.Equal([]string{
		"ACM-100: autopilot resumed ACM-100: continue the run",
		"ACM-101: autopilot resumed ACM-101: continue the run",
	}, s.waker.lines)
	s.Empty(s.device.stopped)
	s.Empty(s.device.killed)
	s.Empty(s.closer.closed)
}

func (s *ResourceTestSuite) TestSchedulingCriticalHoldDoesNotClearWhenItsRankBecomesFirst() {
	s.Require().NoError(s.runs.SetPause(s.Ctx, oldRunKey, domain.PauseFrozen, []int{101, 102}, s.Clock.Now()))

	s.tick(criticalDevice)

	s.Equal(domain.PauseFrozen, s.pauses()[oldRunKey])
	s.Empty(s.device.continued)
}

func (s *ResourceTestSuite) TestFirstRankFrozenPlanningRequiresVerifiedRecovery() {
	for _, condition := range []string{"unknown busy", "unknown calm", "memory high", "memory mid", "recovered busy"} {
		s.Run(condition, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.Require().NoError(child.newStatus(child.guard, 3).Move(child.Ctx, newRunKey, "planning"))
			child.tick(criticalDevice)
			child.Require().Equal(domain.PauseFrozen, child.pauses()[newRunKey])
			child.Require().NoError(child.runs.SetPauseHit(child.Ctx, newRunKey, child.Clock.Now()))
			child.Require().NoError(child.runs.End(child.Ctx, oldRunKey, child.Clock.Now()))
			child.Require().NoError(child.runs.End(child.Ctx, midRunKey, child.Clock.Now()))
			before, err := child.runs.FindByKey(child.Ctx, newRunKey)
			child.Require().NoError(err)
			sample := busyDevice
			switch condition {
			case "unknown busy":
				sample.MemTotal, sample.MemAvailable = 0, 0
			case "unknown calm":
				sample = domain.Resources{Load1: 1, CPUs: 4}
			case "memory high":
				sample = calmDevice
				sample.MemAvailable = gib
			case "memory mid":
				sample = midDevice
			}

			for range 3 { child.tick(sample) }

			after, err := child.runs.FindByKey(child.Ctx, newRunKey)
			child.Require().NoError(err)
			child.Equal(domain.Phase("planning"), after.Phase)
			child.Equal(before.SessionID, after.SessionID)
			child.Equal(before.AgentSession, after.AgentSession)
			if condition == "recovered busy" {
				child.Equal(domain.PauseNone, after.Pause)
				child.ElementsMatch([]int{301, 302}, child.device.continued)
				child.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, child.waker.lines)
			} else {
				child.Equal(domain.PauseFrozen, after.Pause)
				child.True(after.PauseHit)
				child.Equal(before.PausedPIDs, after.PausedPIDs)
				child.Empty(child.device.continued)
				child.Empty(child.waker.lines)
			}
			child.Empty(child.closer.closed)
			child.Empty(child.device.killed)
		})
	}
}

func (s *ResourceTestSuite) TestFirstRankFrozenExecutionWaitsForVerifiedCalmRecovery() {
	for _, work := range []string{"proof", "tool", "planning proof"} {
		s.Run(work, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			if work == "planning proof" {
				child.Require().NoError(child.newStatus(child.guard, 3).Move(child.Ctx, newRunKey, "planning"))
			} else {
				child.Require().Equal(socket.CodeOK, child.enterQA(newRunKey).Code)
			}
			if work != "tool" {
				gate := child.runningGate(newRunKey)
				defer func() { child.steps.Stop(newRunKey); <-gate }()
			} else {
				child.startTool(newRunKey, 399)
			}
			child.tick(criticalDevice)
			child.Require().Equal(domain.PauseFrozen, child.pauses()[newRunKey])
			child.Require().NoError(child.runs.End(child.Ctx, oldRunKey, child.Clock.Now()))
			child.Require().NoError(child.runs.End(child.Ctx, midRunKey, child.Clock.Now()))
			before, err := child.runs.FindByKey(child.Ctx, newRunKey)
			child.Require().NoError(err)

			child.tick(busyDevice)
			child.Equal(domain.PauseFrozen, child.pauses()[newRunKey])
			child.Empty(child.device.continued)
			for range 3 { child.tick(domain.Resources{Load1: 1, CPUs: 4}) }
			child.Equal(domain.PauseFrozen, child.pauses()[newRunKey])
			child.Empty(child.device.continued)
			child.tick(calmDevice)
			child.Equal(domain.PauseFrozen, child.pauses()[newRunKey], "one verified calm tick is insufficient")
			child.Empty(child.device.continued)
			child.tick(calmDevice)

			after, err := child.runs.FindByKey(child.Ctx, newRunKey)
			child.Require().NoError(err)
			child.Equal(domain.PauseNone, after.Pause)
			child.ElementsMatch(before.PausedPIDs, child.device.continued)
			child.Equal(before.Phase, after.Phase)
			child.Equal(before.SessionID, after.SessionID)
			if work != "tool" { child.Equal([]domain.IssueKey{newRunKey}, child.steps.Running()) }
			child.Empty(child.waker.lines)
			child.Empty(child.closer.closed)
			child.Empty(child.device.killed)
		})
	}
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

type stopTestMachine struct {
	instances map[int]domain.ProcessStatus
	owned     map[string][]int
	before    func(context.Context, domain.ProcessIdentity, syscall.Signal) error
	signals   []domain.ProcessIdentity
}

func newStopTestMachine() *stopTestMachine {
	return &stopTestMachine{instances: map[int]domain.ProcessStatus{}, owned: map[string][]int{}}
}

func (m *stopTestMachine) add(pid int, state byte, dir string) domain.ProcessIdentity {
	id := domain.ProcessIdentity{PID: pid, StartTicks: uint64(pid) * 20, BootID: "boot-a", PIDNamespace: 7}
	m.instances[pid] = domain.ProcessStatus{Identity: id, State: state}
	if dir != "" {
		m.owned[dir] = append(m.owned[dir], pid)
	}
	return id
}

func (m *stopTestMachine) FreezeCandidates(_ context.Context, dir string, _ []string) ([]domain.ProcessStatus, error) {
	var candidates []domain.ProcessStatus
	for _, pid := range m.owned[dir] {
		if status, ok := m.instances[pid]; ok {
			candidates = append(candidates, status)
		}
	}
	return candidates, nil
}

func (m *stopTestMachine) InspectInstance(_ context.Context, id domain.ProcessIdentity) (domain.ProcessStatus, bool, error) {
	status, ok := m.instances[id.PID]
	if !ok || status.Identity != id {
		return domain.ProcessStatus{}, false, nil
	}
	return status, true, nil
}

func (m *stopTestMachine) SignalInstance(ctx context.Context, id domain.ProcessIdentity, signal syscall.Signal) (bool, error) {
	status, exists, err := m.InspectInstance(ctx, id)
	if err != nil || !exists {
		return false, err
	}
	m.signals = append(m.signals, id)
	if m.before != nil {
		if err := m.before(ctx, id, signal); err != nil {
			return false, err
		}
	}
	switch signal {
	case syscall.SIGSTOP:
		status.State = 'T'
	case syscall.SIGCONT:
		status.State = 'S'
	default:
		return false, fmt.Errorf("unexpected test signal %v", signal)
	}
	m.instances[id.PID] = status
	return true, nil
}

type unwritableStopJournal struct {
	*repository.StopJournal
	err error
}

func (j unwritableStopJournal) SaveStops(context.Context, domain.IssueKey, []domain.ProcessIdentity) error {
	return j.err
}

func (s *ResourceTestSuite) stopRecoveryWatch(machine *stopTestMachine, journal usecase.IStopJournal) *usecase.ResourceWatch {
	return usecase.NewResourceWatch(usecase.ResourceWatchData{
		Limits: testLimits, ResumeTicks: 2, Projects: s.projects, Sampler: s.device, Processes: s.device,
		ProcessControl: machine, StopJournal: journal, Runs: s.runs, Guard: s.guard,
		Waker: s.waker, Tests: s.tests, Steps: s.steps, Sessions: s.closer, Asides: s.runs, Now: s.Clock.Now,
	})
}

func (s *ResourceTestSuite) TestFreezeRefusesToStopWhenTheJournalCannotWrite() {
	journalErr := errors.New("cannot write stop intent")
	journal := unwritableStopJournal{StopJournal: repository.NewStopJournal(s.T().TempDir()), err: journalErr}
	machine := newStopTestMachine()
	id := machine.add(301, 'S', fmt.Sprintf("/runs/%s", newRunKey))
	s.device.sample = criticalDevice

	err := s.stopRecoveryWatch(machine, journal).Tick(s.Ctx)

	s.ErrorIs(err, journalErr)
	s.Equal(byte('S'), machine.instances[id.PID].State)
	s.Empty(machine.signals)
	s.Empty(s.device.stopped, "freeze must not fall back to numeric STOP")
}

func (s *ResourceTestSuite) TestFreezeRecordsEachStopBeforeSignalAndRecoversAfterInterruption() {
	interrupted := errors.New("interrupted during STOP")
	dir := s.T().TempDir()
	machine := newStopTestMachine()
	base := fmt.Sprintf("/runs/%s", newRunKey)
	first, second := machine.add(301, 'S', base), machine.add(302, 'S', base)
	observed := map[domain.ProcessIdentity][]domain.ProcessIdentity{}
	machine.before = func(ctx context.Context, id domain.ProcessIdentity, sig syscall.Signal) error {
		if sig != syscall.SIGSTOP {
			return nil
		}
		durable, err := repository.NewStopJournal(dir).LoadStops(ctx, newRunKey)
		if err != nil {
			return err
		}
		observed[id] = durable
		if len(observed) == 2 {
			return interrupted
		}
		return nil
	}
	s.device.sample = criticalDevice

	err := s.stopRecoveryWatch(machine, repository.NewStopJournal(dir)).Tick(s.Ctx)

	s.Require().ErrorIs(err, interrupted)
	for _, id := range []domain.ProcessIdentity{first, second} {
		s.Contains(observed[id], id, "this identity must survive reopening before the STOP")
	}
	s.ElementsMatch([]byte{'S', 'T'}, []byte{machine.instances[first.PID].State, machine.instances[second.PID].State})
	s.Require().NoError(s.runs.SetPause(s.Ctx, newRunKey, domain.PauseNone, nil, s.Clock.Now()))
	s.Require().NoError(s.stopRecoveryWatch(machine, repository.NewStopJournal(dir)).RecoverStopped(s.Ctx))
	s.Equal(byte('S'), machine.instances[first.PID].State)
	s.Equal(byte('S'), machine.instances[second.PID].State)
}

func (s *ResourceTestSuite) TestFreezeRecordsAndCalmThawsTheLateChild() {
	journal := repository.NewStopJournal(s.T().TempDir())
	machine := newStopTestMachine()
	base := fmt.Sprintf("/runs/%s", newRunKey)
	parent := machine.add(301, 'S', base)
	var late domain.ProcessIdentity
	machine.before = func(_ context.Context, id domain.ProcessIdentity, sig syscall.Signal) error {
		if id == parent && sig == syscall.SIGSTOP {
			late = machine.add(303, 'S', base)
		}
		return nil
	}
	s.watch = s.stopRecoveryWatch(machine, journal)

	s.tick(criticalDevice)

	s.Require().NotZero(late.PID, "the fake parent must create the child as it stops")
	s.Equal(byte('T'), machine.instances[late.PID].State)
	stops, err := journal.LoadStops(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.ElementsMatch([]domain.ProcessIdentity{parent, late}, stops)

	s.tick(calmDevice)
	s.tick(calmDevice)

	s.Equal(byte('S'), machine.instances[parent.PID].State)
	s.Equal(byte('S'), machine.instances[late.PID].State)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestStartupRecoversRecordedStopWithoutLiveRun() {
	const missing = domain.IssueKey("ACM-99")
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	machine := newStopTestMachine()
	ended := machine.add(401, 'T', "")
	removed := machine.add(402, 'T', "")
	s.Require().NoError(s.runs.End(s.Ctx, oldRunKey, s.Clock.Now()))
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{ended}))
	s.Require().NoError(journal.SaveStops(s.Ctx, missing, []domain.ProcessIdentity{removed}))

	s.Require().NoError(s.stopRecoveryWatch(machine, repository.NewStopJournal(dir)).RecoverStopped(s.Ctx))

	s.Equal(byte('S'), machine.instances[ended.PID].State)
	s.Equal(byte('S'), machine.instances[removed.PID].State)
	s.ElementsMatch([]domain.ProcessIdentity{ended, removed}, machine.signals)
}

func (s *ResourceTestSuite) TestStartupRecoversUncoveredRecordButPreservesLiveFreeze() {
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	machine := newStopTestMachine()
	orphan := machine.add(411, 'T', "")
	frozen := machine.add(412, 'T', fmt.Sprintf("/runs/%s", midRunKey))
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{orphan}))
	s.Require().NoError(journal.SaveStops(s.Ctx, midRunKey, []domain.ProcessIdentity{frozen}))
	s.Require().NoError(s.runs.SetPause(s.Ctx, midRunKey, domain.PauseFrozen, []int{frozen.PID}, s.Clock.Now()))

	reopened := repository.NewStopJournal(dir)
	s.Require().NoError(s.stopRecoveryWatch(machine, reopened).RecoverStopped(s.Ctx))

	s.Equal(byte('S'), machine.instances[orphan.PID].State)
	s.Equal(byte('T'), machine.instances[frozen.PID].State)
	s.Equal([]domain.ProcessIdentity{orphan}, machine.signals)
	s.Equal(domain.PauseFrozen, s.pauses()[midRunKey])
	retained, err := reopened.LoadStops(s.Ctx, midRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{frozen}, retained)
}

func (s *ResourceTestSuite) TestStartupRefusesAReusedPIDFromTheJournal() {
	journal := repository.NewStopJournal(s.T().TempDir())
	machine := newStopTestMachine()
	replacement := machine.add(413, 'T', "")
	stale := replacement
	stale.StartTicks--
	orphan := machine.add(414, 'T', "")
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{stale, orphan}))

	s.Require().NoError(s.stopRecoveryWatch(machine, journal).RecoverStopped(s.Ctx))

	s.Equal(byte('T'), machine.instances[replacement.PID].State)
	s.Equal(byte('S'), machine.instances[orphan.PID].State)
	s.Equal([]domain.ProcessIdentity{orphan}, machine.signals)
	s.Empty(s.device.continued, "a numeric continue may target the replacement")
}

func (s *ResourceTestSuite) TestStartupRecoversUnrecordedOwnedStop() {
	machine := newStopTestMachine()
	orphan := machine.add(421, 'T', fmt.Sprintf("/runs/%s", oldRunKey))
	journal := repository.NewStopJournal(s.T().TempDir())

	s.Require().NoError(s.stopRecoveryWatch(machine, journal).RecoverStopped(s.Ctx))

	s.Equal(byte('S'), machine.instances[orphan.PID].State)
	s.Equal([]domain.ProcessIdentity{orphan}, machine.signals)
}

// a damaged stop record must not block recovery based on independent live ownership.
func (s *ResourceTestSuite) TestStartupRecoversOwnedStopWithAMalformedRecord() {
	const damaged = "{"
	dir := s.T().TempDir()
	path := filepath.Join(dir, fmt.Sprintf("run-stops-%s.json", oldRunKey))
	s.Require().NoError(os.WriteFile(path, []byte(damaged), 0o600))
	machine := newStopTestMachine()
	orphan := machine.add(425, 'T', fmt.Sprintf("/runs/%s", oldRunKey))
	unrelated := machine.add(426, 'T', "")

	err := s.stopRecoveryWatch(machine, repository.NewStopJournal(dir)).RecoverStopped(s.Ctx)

	s.ErrorContains(err, "cannot decode stop record")
	s.Equal(byte('S'), machine.instances[orphan.PID].State)
	s.Equal(byte('T'), machine.instances[unrelated.PID].State)
	s.Equal([]domain.ProcessIdentity{orphan}, machine.signals)
	record, err := os.ReadFile(path)
	s.Require().NoError(err)
	s.Equal(damaged, string(record))
}

func (s *ResourceTestSuite) TestStartupRefusesUnrelatedTracingAndRunningLegacyProcesses() {
	machine := newStopTestMachine()
	base := fmt.Sprintf("/runs/%s", oldRunKey)
	orphan := machine.add(431, 'T', base)
	traced := machine.add(432, 't', base)
	running := machine.add(433, 'S', base)
	unrelated := machine.add(434, 'T', "")
	journal := repository.NewStopJournal(s.T().TempDir())

	s.Require().NoError(s.stopRecoveryWatch(machine, journal).RecoverStopped(s.Ctx))

	s.Equal(byte('S'), machine.instances[orphan.PID].State)
	s.Equal(byte('t'), machine.instances[traced.PID].State)
	s.Equal(byte('S'), machine.instances[running.PID].State)
	s.Equal(byte('T'), machine.instances[unrelated.PID].State)
	s.Equal([]domain.ProcessIdentity{orphan}, machine.signals)
}

func (s *ResourceTestSuite) TestStartupRetriesFailedContinueFromTheReopenedJournal() {
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	machine := newStopTestMachine()
	orphan := machine.add(441, 'T', "")
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{orphan}))
	failed := errors.New("continue temporarily unavailable")
	machine.before = func(context.Context, domain.ProcessIdentity, syscall.Signal) error { return failed }

	err := s.stopRecoveryWatch(machine, journal).RecoverStopped(s.Ctx)

	s.ErrorContains(err, failed.Error())
	s.Equal(byte('T'), machine.instances[orphan.PID].State)
	reopened := repository.NewStopJournal(dir)
	remaining, err := reopened.LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{orphan}, remaining)
	machine.before = nil
	s.Require().NoError(s.stopRecoveryWatch(machine, reopened).RecoverStopped(s.Ctx))
	s.Equal(byte('S'), machine.instances[orphan.PID].State)
}

func (s *ResourceTestSuite) TestStartupContinuesOtherProcessesAfterAContinueFailure() {
	journal := repository.NewStopJournal(s.T().TempDir())
	machine := newStopTestMachine()
	failed, other := machine.add(451, 'T', ""), machine.add(452, 'T', "")
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{failed, other}))
	refusal := errors.New("continue blocked for one process")
	machine.before = func(_ context.Context, id domain.ProcessIdentity, _ syscall.Signal) error {
		if id == failed {
			return refusal
		}
		return nil
	}

	err := s.stopRecoveryWatch(machine, journal).RecoverStopped(s.Ctx)

	s.ErrorContains(err, refusal.Error())
	s.Equal(byte('T'), machine.instances[failed.PID].State)
	s.Equal(byte('S'), machine.instances[other.PID].State)
	remaining, err := journal.LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{failed}, remaining)
}

func (s *ResourceTestSuite) TestStopRecoveryRetriesOnResourceTickWithoutReleasingAnUnrecordedStop() {
	const missing = domain.IssueKey("ACM-99")
	dir := s.T().TempDir()
	machine := newStopTestMachine()
	recorded := machine.add(461, 'T', "")
	unrecorded := machine.add(462, 'T', fmt.Sprintf("/runs/%s", oldRunKey))
	journal := repository.NewStopJournal(dir)
	s.Require().NoError(journal.SaveStops(s.Ctx, missing, []domain.ProcessIdentity{recorded}))
	refusal := errors.New("continue temporarily refused")
	machine.before = func(context.Context, domain.ProcessIdentity, syscall.Signal) error { return refusal }
	s.watch = s.stopRecoveryWatch(machine, journal)

	s.tick(calmDevice)

	remaining, err := repository.NewStopJournal(dir).LoadStops(s.Ctx, missing)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{recorded}, remaining)
	s.Equal(byte('T'), machine.instances[recorded.PID].State)
	machine.before = nil
	s.tick(calmDevice)

	s.Equal(byte('S'), machine.instances[recorded.PID].State)
	s.Equal(byte('T'), machine.instances[unrecorded.PID].State)
	s.Equal([]domain.ProcessIdentity{recorded, recorded}, machine.signals)
	remaining, err = journal.LoadStops(s.Ctx, missing)
	s.Require().NoError(err)
	s.Empty(remaining)
}

func (s *ResourceTestSuite) TestStopRecoveryReleaseKeepsFreezeAndIntentAfterContinueFailure() {
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	machine := newStopTestMachine()
	id := machine.add(471, 'T', "")
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{id}))
	s.Require().NoError(s.runs.SetPause(s.Ctx, oldRunKey, domain.PauseFrozen, []int{id.PID}, s.Clock.Now()))
	refusal := errors.New("handle not available for continue")
	machine.before = func(context.Context, domain.ProcessIdentity, syscall.Signal) error { return refusal }
	watch := s.stopRecoveryWatch(machine, journal)

	s.ErrorIs(watch.Release(s.Ctx, oldRunKey), refusal)

	run, err := s.runs.FindByKey(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseFrozen, run.Pause)
	s.Equal([]int{id.PID}, run.PausedPIDs)
	current, err := repository.NewStopJournal(dir).LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{id}, current)
	s.Equal(byte('T'), machine.instances[id.PID].State)
	s.Empty(s.waker.lines)

	machine.before = nil
	s.Require().NoError(watch.Release(s.Ctx, oldRunKey))
	s.Equal(byte('S'), machine.instances[id.PID].State)
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
}

func (s *ResourceTestSuite) TestStopRecoveryReleaseUsesLegacyOwnershipNotNumericMembership() {
	machine := newStopTestMachine()
	owned := machine.add(481, 'T', fmt.Sprintf("/runs/%s", oldRunKey))
	reused := machine.add(482, 'T', fmt.Sprintf("/runs/%s", midRunKey))
	s.Require().NoError(s.runs.SetPause(s.Ctx, oldRunKey, domain.PauseFrozen, []int{reused.PID}, s.Clock.Now()))
	journal := repository.NewStopJournal(s.T().TempDir())

	s.Require().NoError(s.stopRecoveryWatch(machine, journal).Release(s.Ctx, oldRunKey))

	s.Equal([]domain.ProcessIdentity{owned}, machine.signals)
	s.Equal(byte('S'), machine.instances[owned.PID].State)
	s.Equal(byte('T'), machine.instances[reused.PID].State)
	s.Empty(s.device.continued)
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
}

func (s *ResourceTestSuite) TestStopRecoveryShutdownKeepsFailedFreezeAndThawsTheNextRun() {
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	machine := newStopTestMachine()
	failed, other := machine.add(491, 'T', ""), machine.add(492, 'T', "")
	for key, id := range map[domain.IssueKey]domain.ProcessIdentity{oldRunKey: failed, midRunKey: other} {
		s.Require().NoError(journal.SaveStops(s.Ctx, key, []domain.ProcessIdentity{id}))
		s.Require().NoError(s.runs.SetPause(s.Ctx, key, domain.PauseFrozen, []int{id.PID}, s.Clock.Now()))
	}
	machine.before = func(_ context.Context, id domain.ProcessIdentity, _ syscall.Signal) error {
		if id == failed {
			return errors.New("cannot reach process handle")
		}
		return nil
	}
	watch := usecase.NewResourceWatch(usecase.ResourceWatchData{
		MeterTick: time.Hour, ProcessControl: machine, StopJournal: journal, Runs: s.runs, Guard: s.guard,
		Now: s.Clock.Now, Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	ctx, cancel := context.WithCancel(s.Ctx)
	cancel()

	s.Require().ErrorIs(watch.Run(ctx), context.Canceled)

	s.Equal(byte('T'), machine.instances[failed.PID].State)
	s.Equal(byte('S'), machine.instances[other.PID].State)
	s.Equal(domain.PauseFrozen, s.pauses()[oldRunKey])
	s.Equal(domain.PauseStep, s.pauses()[midRunKey])
	remaining, err := repository.NewStopJournal(dir).LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{failed}, remaining)
}

func (s *ResourceTestSuite) TestStopRecoveryLeavesTracedIntentUntilTracerDetaches() {
	journal := repository.NewStopJournal(s.T().TempDir())
	machine := newStopTestMachine()
	id := machine.add(493, 't', "")
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{id}))
	watch := s.stopRecoveryWatch(machine, journal)

	repaired, err := watch.RepairStopped(s.Ctx, oldRunKey)

	s.ErrorContains(err, "traced")
	s.False(repaired)
	s.Empty(machine.signals)
	remaining, err := journal.LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{id}, remaining)
	machine.add(id.PID, 'T', "")

	repaired, err = watch.RepairStopped(s.Ctx, oldRunKey)

	s.Require().NoError(err)
	s.True(repaired)
	s.Equal([]domain.ProcessIdentity{id}, machine.signals)
	s.Equal(byte('S'), machine.instances[id.PID].State)
}

// final scope refusal must discard only the refused intent, not the unresolved intent.
func (s *ResourceTestSuite) TestFreezeDropsMovedIntentButKeepsUnresolvedIntent() {
	const agentPID, ownedPID, movedPID, unresolvedPID = 510, 511, 512, 513
	const uid = 1200
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	base := fmt.Sprintf("/runs/%s", newRunKey)
	sibling := fmt.Sprintf("/runs/%s", midRunKey)
	machine := newStopTestMachine()
	processes := fakeStopScope{}
	for _, pid := range []int{agentPID, ownedPID, movedPID, unresolvedPID} {
		name, parent := "go", agentPID
		if pid == agentPID {
			name, parent = "opencode", 1
		}
		machine.add(pid, 'S', base)
		processes[pid] = proc.ProcessInfo{
			Status: machine.instances[pid], ParentPID: parent, EffectiveUID: uid,
			WorkingDir: base, Name: name, Executable: filepath.Join("/usr/bin", name),
		}
	}
	var stops []int
	control := proc.NewProcessControl(proc.ProcessControlData{
		Inspector: processes, EffectiveUID: uid,
		OpenHandle: func(pid int) (proc.IProcessHandle, error) {
			process := processes[pid]
			switch pid {
			case movedPID:
				process.WorkingDir = sibling
				processes[pid] = process
			case unresolvedPID:
				return nil, syscall.EACCES
			}
			return fakeStopScopeHandle(func(sig syscall.Signal) error {
				s.Require().Equal(syscall.SIGSTOP, sig)
				stops = append(stops, pid)
				process.Status.State = 'T'
				processes[pid] = process
				return nil
			}), nil
		},
	})
	watch := usecase.NewResourceWatch(usecase.ResourceWatchData{
		Limits: testLimits, ResumeTicks: 2, Projects: s.projects, Sampler: s.device, Processes: s.device,
		ProcessControl: control, StopJournal: journal, Runs: s.runs, Guard: s.guard,
		Waker: s.waker, Tests: s.tests, Steps: s.steps, Sessions: s.closer, Asides: s.runs, Now: s.Clock.Now,
	})
	s.device.sample = criticalDevice

	s.Require().ErrorIs(watch.Tick(s.Ctx), syscall.EACCES)

	s.Equal([]int{ownedPID}, stops)
	s.Equal(byte('T'), processes[ownedPID].Status.State)
	s.Equal(byte('S'), processes[movedPID].Status.State)
	s.Equal(byte('S'), processes[unresolvedPID].Status.State)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseFrozen, run.Pause)
	s.ElementsMatch([]int{ownedPID, unresolvedPID}, run.PausedPIDs)
	remaining, err := repository.NewStopJournal(dir).LoadStops(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.ElementsMatch([]domain.ProcessIdentity{processes[ownedPID].Status.Identity, processes[unresolvedPID].Status.Identity}, remaining)
	s.Empty(s.device.stopped)
}

// stale legacy membership must not hide either type of unexpected stop in a different run.
func (s *ResourceTestSuite) TestStartupRepairsStopsDespiteAnotherRunsStaleLegacyMembership() {
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	machine := newStopTestMachine()
	oldBase := fmt.Sprintf("/runs/%s", oldRunKey)
	recorded := machine.add(521, 'T', oldBase)
	unrecorded := machine.add(522, 'T', oldBase)
	legacy := machine.add(523, 'T', fmt.Sprintf("/runs/%s", midRunKey))
	exact := machine.add(524, 'T', "")
	s.Require().NoError(s.runs.SetPause(s.Ctx, midRunKey, domain.PauseFrozen, []int{recorded.PID, unrecorded.PID, legacy.PID}, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPause(s.Ctx, newRunKey, domain.PauseFrozen, []int{exact.PID}, s.Clock.Now()))
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{recorded, legacy, exact}))
	s.Require().NoError(journal.SaveStops(s.Ctx, newRunKey, []domain.ProcessIdentity{exact}))

	reopened := repository.NewStopJournal(dir)
	s.Require().NoError(s.stopRecoveryWatch(machine, reopened).RecoverStopped(s.Ctx))

	s.ElementsMatch([]domain.ProcessIdentity{recorded, unrecorded}, machine.signals)
	s.Equal(byte('S'), machine.instances[recorded.PID].State)
	s.Equal(byte('S'), machine.instances[unrecorded.PID].State)
	s.Equal(byte('T'), machine.instances[legacy.PID].State)
	s.Equal(byte('T'), machine.instances[exact.PID].State)
	s.Equal(domain.PauseFrozen, s.pauses()[midRunKey])
	s.Equal(domain.PauseFrozen, s.pauses()[newRunKey])
	remaining, err := reopened.LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.ElementsMatch([]domain.ProcessIdentity{legacy, exact}, remaining)
	current, err := reopened.LoadStops(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{exact}, current)
}

// failed ownership discovery must not thaw a possibly covered stop or block unrelated recovery.
func (s *ResourceTestSuite) TestStartupDefersOnlyUnverifiedLegacyFreezeMembers() {
	const coveredPID, stalePID, unrecordedPID, unrelatedPID, reusedPID = 541, 542, 543, 544, 545
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	oldBase := fmt.Sprintf("/runs/%s", oldRunKey)
	frozenBase := fmt.Sprintf("/runs/%s", midRunKey)
	machine := newStopTestMachine()
	covered := machine.add(coveredPID, 'T', frozenBase)
	stale := machine.add(stalePID, 'T', oldBase)
	unrecorded := machine.add(unrecordedPID, 'T', oldBase)
	unrelated := machine.add(unrelatedPID, 'T', oldBase)
	reused := machine.add(reusedPID, 'T', oldBase)
	previous := reused
	previous.StartTicks--
	members := []int{covered.PID, stale.PID, unrecorded.PID, reused.PID}
	s.Require().NoError(s.runs.SetPause(s.Ctx, midRunKey, domain.PauseFrozen, members, s.Clock.Now()))
	s.Require().NoError(journal.SaveStops(s.Ctx, oldRunKey, []domain.ProcessIdentity{covered, stale, unrelated, reused}))
	s.Require().NoError(journal.SaveStops(s.Ctx, midRunKey, []domain.ProcessIdentity{previous}))
	discoveryErr := errors.New("cannot list frozen run processes")
	control := &failingStopDiscovery{stopTestMachine: machine, dir: frozenBase, err: discoveryErr}
	watch := usecase.NewResourceWatch(usecase.ResourceWatchData{
		ProcessControl: control, StopJournal: repository.NewStopJournal(dir), Runs: s.runs, Guard: s.guard,
	})

	s.ErrorIs(watch.RecoverStopped(s.Ctx), discoveryErr)

	s.ElementsMatch([]domain.ProcessIdentity{unrelated, reused}, machine.signals)
	s.Equal(byte('T'), machine.instances[covered.PID].State)
	s.Equal(byte('T'), machine.instances[stale.PID].State)
	s.Equal(byte('T'), machine.instances[unrecorded.PID].State)
	remaining, err := repository.NewStopJournal(dir).LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.ElementsMatch([]domain.ProcessIdentity{covered, stale}, remaining)
	run, err := s.runs.FindByKey(s.Ctx, midRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseFrozen, run.Pause)
	s.ElementsMatch(members, run.PausedPIDs)

	control.err = nil
	machine.signals = nil
	s.Require().NoError(watch.RecoverStopped(s.Ctx))

	s.ElementsMatch([]domain.ProcessIdentity{stale, unrecorded}, machine.signals)
	s.Equal(byte('T'), machine.instances[covered.PID].State)
	s.Equal(byte('S'), machine.instances[stale.PID].State)
	s.Equal(byte('S'), machine.instances[unrecorded.PID].State)
	remaining, err = repository.NewStopJournal(dir).LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{covered}, remaining)
	run, err = s.runs.FindByKey(s.Ctx, midRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseFrozen, run.Pause)
	s.ElementsMatch(members, run.PausedPIDs)
}

// an ended release failure must not block later ended releases or calm thaw.
func (s *ResourceTestSuite) TestResourceTickContinuesReleasesAndCalmThawAfterEndedReleaseFailure() {
	dir := s.T().TempDir()
	journal := repository.NewStopJournal(dir)
	machine := newStopTestMachine()
	failed := machine.add(531, 'T', "")
	later := machine.add(532, 'T', fmt.Sprintf("/runs/%s", midRunKey))
	active := machine.add(533, 'T', "")
	for key, id := range map[domain.IssueKey]domain.ProcessIdentity{oldRunKey: failed, midRunKey: later, newRunKey: active} {
		s.Require().NoError(s.runs.SetPause(s.Ctx, key, domain.PauseFrozen, []int{id.PID}, s.Clock.Now()))
	}
	for key, id := range map[domain.IssueKey]domain.ProcessIdentity{oldRunKey: failed, newRunKey: active} {
		s.Require().NoError(journal.SaveStops(s.Ctx, key, []domain.ProcessIdentity{id}))
	}
	for _, key := range []domain.IssueKey{oldRunKey, midRunKey} {
		s.Require().NoError(s.runs.End(s.Ctx, key, s.Clock.Now()))
	}
	refusal := errors.New("cannot continue ended run")
	machine.before = func(_ context.Context, id domain.ProcessIdentity, sig syscall.Signal) error {
		s.Require().Equal(syscall.SIGCONT, sig)
		if id == failed {
			return refusal
		}
		return nil
	}
	watch := s.stopRecoveryWatch(machine, journal)
	s.device.sample = calmDevice

	err := watch.Tick(s.Ctx)
	s.ErrorIs(err, refusal)
	s.ErrorContains(err, fmt.Sprintf("cannot release ended run %s", oldRunKey))
	s.Equal(byte('S'), machine.instances[later.PID].State)
	s.Equal(domain.PauseNone, s.pauses()[midRunKey])
	s.Equal(byte('T'), machine.instances[active.PID].State)

	s.ErrorIs(watch.Tick(s.Ctx), refusal)
	s.Equal(byte('S'), machine.instances[active.PID].State)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
	s.Equal(byte('T'), machine.instances[failed.PID].State)
	run, err := s.runs.FindByKey(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseFrozen, run.Pause)
	s.Equal([]int{failed.PID}, run.PausedPIDs)
	reopened := repository.NewStopJournal(dir)
	remaining, err := reopened.LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal([]domain.ProcessIdentity{failed}, remaining)
	activeStops, err := reopened.LoadStops(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Empty(activeStops)

	machine.before = nil
	s.Require().NoError(s.stopRecoveryWatch(machine, reopened).Tick(s.Ctx))
	s.Equal(byte('S'), machine.instances[failed.PID].State)
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	remaining, err = reopened.LoadStops(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Empty(remaining)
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
	return socket.InitialProofStage(s.newStatus(s.newAsk(), 3), s.runs,
		socket.QALane(s.watch, s.steps, s.runs, s.newAsk(), s.Clock.Now, handler))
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
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)

	resp := s.enterQA(newRunKey)
	s.tick(calmDevice)

	s.Equal(socket.CodePaused, resp.Code)
	s.Contains(resp.Error, "it needs 3000 MB")
	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseLane}, s.pauses())
	s.Empty(s.closer.closed)
	s.Empty(s.device.killed)
}

func (s *ResourceTestSuite) TestARunWithNoFigureRunsBesideAnotherWhenTheMemoryCoversIt() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodeOK, s.enterQA(midRunKey).Code)
}

func (s *ResourceTestSuite) TestAMeasuredRunIsNeverHeldBackByAnUnmeasuredOne() {
	s.projects.set(gadgetsRepo, domain.MemoryQA, lightQA)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.setProduct(newRunKey, "gadgets")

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

func (s *ResourceTestSuite) TestModelPlanningDoesNotWaitForQABudgetOrOrdinaryPressure() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	status := socket.NewStatusHandler(s.newStatus(s.newAsk(), 3))

	resp := s.lane(status)(s.Ctx, socket.Request{Verb: socket.VerbStatus, Key: string(newRunKey), Phase: "planning"})
	for range 3 {
		s.tick(busyDevice)
	}

	s.Equal(socket.CodeOK, resp.Code)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("planning"), run.Phase)
	s.Equal(domain.PauseNone, run.Pause)
	s.False(run.PauseHit)
	s.Empty(s.waker.lines)
	s.Empty(s.device.stopped)
}

func (s *ResourceTestSuite) TestInitialQAAdmissionRecordsTheActualWaitPhase() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	status := socket.NewStatusHandler(s.newStatus(s.newAsk(), 3))

	resp := s.lane(status)(s.Ctx, socket.Request{Verb: socket.VerbStatus, Key: string(newRunKey), Phase: "qa"})

	s.Equal(socket.CodePaused, resp.Code)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("qa"), run.Phase)
	s.Equal(domain.PauseLane, run.Pause)
	s.True(run.PauseHit)
	s.Contains(s.stateChanges(), "st-In QA")
}

func (s *ResourceTestSuite) TestInitialRedWaitsInQAAndReturnsToPlanningOnlyAfterExecution() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	started := 0
	red := s.lane(func(ctx context.Context, req socket.Request) socket.Response {
		run, err := s.runs.FindByKey(ctx, domain.IssueKey(req.Key))
		s.Require().NoError(err)
		s.Equal(domain.Phase("qa"), run.Phase)
		started++
		return socket.Response{Output: "red proven"}
	})
	req := socket.Request{Verb: socket.VerbRed, Key: string(newRunKey), Repo: widgetsRepo}

	s.Equal(socket.CodePaused, red(s.Ctx, req).Code)
	s.Zero(started)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("qa"), run.Phase)
	s.Equal(domain.PauseLane, run.Pause)
	s.tick(calmDevice)
	s.Empty(s.waker.lines)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "review", s.Clock.Now()))
	s.tick(calmDevice)
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.Equal(socket.CodeOK, red(s.Ctx, req).Code)
	s.Equal(1, started)
	run, err = s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("planning"), run.Phase)
	s.Equal(domain.PauseNone, run.Pause)
	s.tick(calmDevice)
	s.Len(s.waker.lines, 1)
}

func (s *ResourceTestSuite) TestLegacyPlanningLaneWaitReconcilesWithoutGrantOrDuplicateWake() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPause(s.Ctx, newRunKey, domain.PauseLane, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, newRunKey, s.Clock.Now()))

	for range 3 {
		s.tick(calmDevice)
	}
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("qa"), run.Phase)
	s.Equal(domain.PauseLane, run.Pause)
	s.True(run.PauseHit)
	s.Empty(s.waker.lines)
	s.Contains(s.stateChanges(), "st-In QA")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "review", s.Clock.Now()))
	s.tick(calmDevice)
	s.tick(calmDevice)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestPlanningDoesNotReserveMemoryFromAnotherQAEntry() {
	s.projects.set(widgetsRepo, domain.MemoryQA, 2000)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(socket.CodeOK, s.enterQA(midRunKey).Code)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestInitialProofDoesNotConsumeAGateRetry() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	red := s.lane(func(context.Context, socket.Request) socket.Response { return socket.Response{} })
	s.Require().Equal(socket.CodeOK, red(s.Ctx, socket.Request{Verb: socket.VerbRed, Key: string(newRunKey), Repo: widgetsRepo}).Code)

	s.Require().NoError(s.newStatus(s.newAsk(), 3).Move(s.Ctx, newRunKey, "implementing"))

	loops, err := s.runs.Loops(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Zero(loops[domain.LoopGate])
}

func (s *ResourceTestSuite) TestExistingProofInPlanningKeepsItsPhaseRestriction() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	s.Require().NoError(s.runs.SetRedBase(s.Ctx, newRunKey, domain.RedBase{Repo: widgetsRepo, TestsSHA: "tests", BaseSHA: "base"}, s.Clock.Now()))
	red := s.lane(func(ctx context.Context, req socket.Request) socket.Response {
		run, err := s.runs.FindByKey(ctx, domain.IssueKey(req.Key))
		s.Require().NoError(err)
		s.Equal(domain.Phase("planning"), run.Phase)
		return socket.Response{Code: socket.CodeError, Error: "automated re-proof requires QA"}
	})

	resp := red(s.Ctx, socket.Request{Verb: socket.VerbRed, Key: string(newRunKey), Repo: widgetsRepo})

	s.Equal(socket.CodeError, resp.Code)
	s.Empty(s.stateChanges())
}

func (s *ResourceTestSuite) TestLegacyPlanningWaitCannotBypassOwnerStartup() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPause(s.Ctx, newRunKey, domain.PauseLane, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, newRunKey, s.Clock.Now()))
	s.ownerTest()
	started := false
	red := s.lane(func(context.Context, socket.Request) socket.Response {
		started = true
		return socket.Response{}
	})

	s.tick(calmDevice)
	resp := red(s.Ctx, socket.Request{Verb: socket.VerbRed, Key: string(newRunKey), Repo: widgetsRepo})

	s.Equal(socket.CodePaused, resp.Code)
	s.False(started)
	s.Empty(s.waker.lines)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("qa"), run.Phase)
	s.Equal(domain.PauseLane, run.Pause)
}

func (s *ResourceTestSuite) TestCriticalMemoryStillProtectsProcessesInPlanning() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))

	s.tick(criticalDevice)

	s.Equal(domain.PauseFrozen, s.pauses()[newRunKey])
	s.Equal([]int{301, 302}, s.device.stopped)
}

func (s *ResourceTestSuite) TestPlanningCriticalFreezeRecoversWhenMemoryIsSafeDespiteBusyCPU() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	s.tick(criticalDevice)
	s.Require().Equal(domain.PauseFrozen, s.pauses()[newRunKey])
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, newRunKey, s.Clock.Now()))

	s.tick(busyDevice)

	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
	s.ElementsMatch([]int{301, 302}, s.device.continued)
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.Empty(s.closer.closed)
	s.Empty(s.device.killed)
}

func (s *ResourceTestSuite) TestPlanningCriticalRecoveryRetainsExecutionAndRequiresKnownMemory() {
	for _, reason := range []string{"running proof", "detached tool", "unknown memory"} {
		s.Run(reason, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.Require().NoError(child.runs.SetPhase(child.Ctx, newRunKey, "planning", child.Clock.Now()))
			if reason == "running proof" {
				gate := child.runningGate(newRunKey)
				defer func() { child.steps.Stop(newRunKey); <-gate }()
			}
			child.tick(criticalDevice)
			child.Require().Equal(domain.PauseFrozen, child.pauses()[newRunKey])
			if reason == "detached tool" { child.startTool(newRunKey, 399) }
			sample := busyDevice
			if reason == "unknown memory" { sample.MemTotal, sample.MemAvailable = 0, 0 }

			child.tick(sample)

			child.Equal(domain.PauseFrozen, child.pauses()[newRunKey])
			child.Empty(child.device.continued)
			child.Empty(child.closer.closed)
		})
	}
}

func (s *ResourceTestSuite) TestPlanningStepPauseReconcilesWithoutQAMemoryOrRepeatedWake() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPause(s.Ctx, newRunKey, domain.PauseStep, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, newRunKey, s.Clock.Now()))

	for range 3 {
		s.tick(busyDevice)
	}

	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("planning"), run.Phase)
	s.Equal(domain.PauseNone, run.Pause)
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) planningCLI() *CLISuite {
	control := new(CLISuite)
	control.SetT(s.T())
	control.SetupTest()
	mux := socket.NewMux()
	mux.Register(socket.VerbStatus, socket.PlanningStatus(s.watch,
		socket.QALane(s.watch, s.steps, s.runs, s.guard, s.Clock.Now, socket.NewStatusHandler(s.newStatus(s.guard, 3)))))
	control.start(mux)
	return control
}

func (s *ResourceTestSuite) qaCLI(next socket.HandlerFunc) *CLISuite {
	control := new(CLISuite)
	control.SetT(s.T())
	control.SetupTest()
	mux := socket.NewMux()
	for _, verb := range []string{socket.VerbRed, socket.VerbGate, socket.VerbFixtureAccept,
		socket.VerbFixtureReplace, socket.VerbFixturePrepare, socket.VerbFixtureReview, socket.VerbManualPolicyRefresh} {
		mux.Register(verb, socket.QALane(s.watch, s.steps, s.runs, s.guard, s.Clock.Now, next))
	}
	mux.Register(socket.VerbStatus, socket.PlanningStatus(s.watch,
		socket.QALane(s.watch, s.steps, s.runs, s.guard, s.Clock.Now, socket.NewStatusHandler(s.newStatus(s.guard, 3)))))
	control.start(mux)
	return control
}

func (s *ResourceTestSuite) TestNativeOrdinaryStepQARequestQueuesWakesAndRetriesWithoutAdmissionBypass() {
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
			child.device.memory = map[int]uint64{301: 2 * gib, 302: 2 * gib}
			child.device.releaseOnKill = true
			child.Require().Equal(socket.CodeOK, child.enterQA(newRunKey).Code)
			child.Require().NoError(child.runs.SetPriority(child.Ctx, oldRunKey, domain.PriorityUrgent, child.Clock.Now()))
			child.Require().NoError(child.newStatus(child.guard, 3).Move(child.Ctx, midRunKey, "review"))
			for _, key := range []domain.IssueKey{midRunKey, newRunKey} {
				child.Require().NoError(child.runs.SetPause(child.Ctx, key, domain.PauseStep, nil, child.Clock.Now()))
			}
			child.Require().NoError(child.runs.SetRedBase(child.Ctx, midRunKey, domain.RedBase{
				Repo: widgetsRepo, BaseSHA: "contract", TestsSHA: "original-tests", TestIDs: []string{"retained-proof"}, QAFiles: []string{"qa/proof_test.go"},
			}, child.Clock.Now()))
			_, err := child.runs.IncLoop(child.Ctx, midRunKey, domain.LoopReview, child.Clock.Now())
			child.Require().NoError(err)
			before, err := child.runs.FindByKey(child.Ctx, midRunKey)
			child.Require().NoError(err)
			proofs, err := child.runs.Repos(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 8 * gib / 10, Load1: 1, CPUs: 4}
			var executions atomic.Int32
			control := child.qaCLI(func(_ context.Context, req socket.Request) socket.Response {
				child.Equal(socket.VerbFixtureReplace, req.Verb)
				child.Contains(child.steps.Running(), midRunKey)
				executions.Add(1)
				return socket.Response{Output: "replacement admitted"}
			})
			defer control.TearDownTest()
			env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}
			args := []string{"fixture-replace", string(midRunKey), "--repo", widgetsRepo, "--receipt", "rejected-receipt", "--review", "run/review.md"}

			for range 3 {
				code, _, errOut := control.cliRun(env, before.WorktreeBase, args...)
				child.Equal(cli.ExitPaused, code, errOut)
			}

			queued, err := child.runs.FindByKey(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.Require().Equal(domain.PauseLane, queued.Pause)
			child.True(queued.PauseHit)
			child.Equal(domain.Phase("review"), queued.Phase)
			child.Zero(executions.Load())
			child.Empty(child.steps.Running())
			child.Empty(child.waker.lines)
			child.tick(child.device.sample)
			child.Equal(domain.PauseParked, child.pauses()[newRunKey])
			child.Equal([]string{"sess-ACM-3"}, child.closer.closed)
			child.tick(child.device.sample)
			child.Equal([]string{"ACM-2: autopilot resumed ACM-2: continue the run"}, child.waker.lines)
			code, out, errOut := control.cliRun(env, before.WorktreeBase, args...)
			child.Equal(cli.ExitOK, code, errOut)
			child.Contains(out, "replacement admitted")
			child.Equal(int32(1), executions.Load())
			child.Empty(child.steps.Running())
			after, err := child.runs.FindByKey(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.Equal(domain.PauseNone, after.Pause)
			child.False(after.PauseHit)
			child.Equal(before.Phase, after.Phase)
			child.Equal(before.SessionID, after.SessionID)
			child.Equal(before.AgentSession, after.AgentSession)
			stored, err := child.runs.Repos(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.Equal(proofs, stored)
			loops, err := child.runs.Loops(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.Equal(map[domain.Loop]int{domain.LoopReview: 1}, loops)
			child.tick(child.device.sample)
			child.Equal([]string{
				"ACM-2: autopilot resumed ACM-2: continue the run",
				"ACM-3: autopilot resumed ACM-3: continue the run",
			}, child.waker.lines)
		})
	}
}

func (s *ResourceTestSuite) TestNativeQALifecycleOrdinaryHoldsUseMemoryAdmission() {
	for _, verb := range []string{"red", "gate", "fixture-accept", "fixture-replace", "fixture-prepare", "fixture-review", "manual-policy-refresh", "status"} {
		s.Run(verb, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
			child.Require().Equal(socket.CodeOK, child.enterQA(newRunKey).Code)
			child.Require().NoError(child.newStatus(child.guard, 3).Move(child.Ctx, midRunKey, "review"))
			child.Require().NoError(child.runs.SetPause(child.Ctx, midRunKey, domain.PauseStep, nil, child.Clock.Now()))
			var calls atomic.Int32
			control := child.qaCLI(func(context.Context, socket.Request) socket.Response { calls.Add(1); return socket.Response{} })
			defer control.TearDownTest()
			args := []string{verb, string(midRunKey), "--repo", widgetsRepo}
			switch verb {
			case "red", "gate":
				args = append(args, "--sha", "tests")
			case "fixture-accept":
				args = append(args, "--sha", "head", "--before", "base", "--qa-audit", "run/qa.json", "--reviewer-audit", "run/reviewer.json")
			case "fixture-replace":
				args = append(args, "--receipt", "rejected", "--review", "run/review.md")
			case "fixture-prepare":
				args = append(args, "--generation", "generation")
			case "fixture-review":
				args = append(args, "--generation", "generation", "--review", "run/review.md", "--verdict", "PASS")
			case "manual-policy-refresh":
				args = append(args, "--sha", "head", "--reason", "owner maintenance")
			case "status":
				args = []string{verb, string(midRunKey), "qa"}
			}

			for range 2 {
				code, _, errOut := control.viaEnv(args...)
				child.Equal(cli.ExitPaused, code, errOut)
			}

			run, err := child.runs.FindByKey(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.Equal(domain.PauseLane, run.Pause)
			child.True(run.PauseHit)
			child.Zero(calls.Load())
			child.Empty(child.steps.Running())
			child.Empty(child.waker.lines)
			if verb == "status" {
				child.Equal(domain.Phase("qa"), run.Phase)
				loops, err := child.runs.Loops(child.Ctx, midRunKey)
				child.Require().NoError(err)
				child.Equal(map[domain.Loop]int{domain.LoopReview: 1}, loops)
			} else {
				child.Equal(domain.Phase("review"), run.Phase)
			}
		})
	}
}

func (s *ResourceTestSuite) TestNativeQAAdmissionKeepsCriticalAndProtectedWaits() {
	for _, condition := range []string{"critical", "unknown", "frozen", "parked", "owner parked", "owner startup"} {
		s.Run(condition, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.Require().NoError(child.newStatus(child.guard, 3).Move(child.Ctx, midRunKey, "review"))
			pause := domain.PauseStep
			var pids []int
			switch condition {
			case "critical":
				child.device.sample = criticalDevice
			case "unknown":
				child.device.sample = domain.Resources{CPUs: 4}
			case "frozen":
				pause, pids = domain.PauseFrozen, []int{201, 202}
			case "parked":
				pause = domain.PauseParked
			case "owner parked":
				pause = domain.PauseTest
				child.tests.set(true)
			case "owner startup":
				child.tests.set(true)
			}
			child.Require().NoError(child.runs.SetPause(child.Ctx, midRunKey, pause, pids, child.Clock.Now()))
			before, err := child.runs.FindByKey(child.Ctx, midRunKey)
			child.Require().NoError(err)
			owner, held, err := child.tests.Current()
			child.Require().NoError(err)
			var calls atomic.Int32
			control := child.qaCLI(func(context.Context, socket.Request) socket.Response { calls.Add(1); return socket.Response{} })
			defer control.TearDownTest()

			for range 2 {
				code, _, errOut := control.viaEnv("fixture-replace", string(midRunKey), "--repo", widgetsRepo, "--receipt", "rejected", "--review", "run/review.md")
				child.Equal(cli.ExitPaused, code, errOut)
			}

			after, err := child.runs.FindByKey(child.Ctx, midRunKey)
			child.Require().NoError(err)
			if condition == "owner startup" { pause = domain.PauseLane }
			child.Equal(pause, after.Pause)
			child.True(after.PauseHit)
			child.Equal(before.PausedPIDs, after.PausedPIDs)
			child.Equal(before.Phase, after.Phase)
			child.Equal(before.SessionID, after.SessionID)
			current, stillHeld, err := child.tests.Current()
			child.Require().NoError(err)
			child.Equal(owner, current)
			child.Equal(held, stillHeld)
			child.Zero(calls.Load())
			child.Empty(child.steps.Running())
			child.Empty(child.waker.lines)
			child.Empty(child.device.continued)
			child.Empty(child.device.killed)
		})
	}
}

func (s *ResourceTestSuite) TestNativeQAAdmissionCannotDuplicateARunningLocalStep() {
	var calls atomic.Int32
	started, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(finish) }) }
	control := s.qaCLI(func(context.Context, socket.Request) socket.Response {
		if calls.Add(1) == 1 { close(started) }
		<-finish
		return socket.Response{}
	})
	defer control.TearDownTest()
	result, done := make(chan int, 1), make(chan struct{})
	args := []string{"fixture-prepare", string(midRunKey), "--repo", widgetsRepo, "--generation", "generation"}
	go func() { defer close(done); code, _, _ := control.viaEnv(args...); result <- code }()
	defer func() { release(); <-done }()
	select {
	case <-started:
	case code := <-result:
		s.FailNow("the local step did not start", "exit %d", code)
	}
	s.tick(busyDevice)
	s.tick(busyDevice)
	s.Require().Equal(domain.PauseStep, s.pauses()[midRunKey])

	code, _, errOut := control.viaEnv(args...)

	s.Equal(cli.ExitError, code, errOut)
	s.Equal(int32(1), calls.Load())
	s.Equal(domain.PauseStep, s.pauses()[midRunKey])
	s.Equal([]domain.IssueKey{midRunKey}, s.steps.Running())
	s.Empty(s.waker.lines)
	s.Empty(s.device.killed)
	s.Empty(s.closer.closed)
	release()
	s.Equal(cli.ExitOK, <-result)
	s.Empty(s.steps.Running())
}

func (s *ResourceTestSuite) TestNativeQAGrantCannotBypassFreshCriticalMemoryOrLoseItsWake() {
	s.Require().NoError(s.newStatus(s.guard, 3).Move(s.Ctx, midRunKey, "review"))
	s.Require().NoError(s.runs.SetPause(s.Ctx, midRunKey, domain.PauseLane, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, midRunKey, s.Clock.Now()))
	s.tick(calmDevice)
	s.Require().Equal(domain.PauseNone, s.pauses()[midRunKey])
	s.Require().Equal([]string{"ACM-2: autopilot resumed ACM-2: continue the run"}, s.waker.lines)
	s.device.sample = criticalDevice
	var calls atomic.Int32
	control := s.qaCLI(func(context.Context, socket.Request) socket.Response { calls.Add(1); return socket.Response{} })
	defer control.TearDownTest()
	args := []string{"fixture-replace", string(midRunKey), "--repo", widgetsRepo, "--receipt", "rejected", "--review", "run/review.md"}

	code, _, errOut := control.viaEnv(args...)

	s.Equal(cli.ExitPaused, code, errOut)
	run, err := s.runs.FindByKey(s.Ctx, midRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
	s.True(run.PauseHit)
	s.Zero(calls.Load())
	s.Len(s.waker.lines, 1)
	s.tick(calmDevice)
	s.tick(calmDevice)
	s.Equal([]string{
		"ACM-2: autopilot resumed ACM-2: continue the run",
		"ACM-2: autopilot resumed ACM-2: continue the run",
	}, s.waker.lines)
	code, _, errOut = control.viaEnv(args...)
	s.Equal(cli.ExitOK, code, errOut)
	s.Equal(int32(1), calls.Load())
	s.Equal(domain.PauseNone, s.pauses()[midRunKey])
}

func (s *ResourceTestSuite) TestNativeQAAdmissionRechecksMemoryBeforeConvertingAnOrdinaryHold() {
	s.Require().NoError(s.newStatus(s.guard, 3).Move(s.Ctx, midRunKey, "review"))
	s.Require().NoError(s.runs.SetPause(s.Ctx, midRunKey, domain.PauseStep, nil, s.Clock.Now()))
	s.device.samples = []domain.Resources{calmDevice, criticalDevice}
	var calls atomic.Int32
	control := s.qaCLI(func(context.Context, socket.Request) socket.Response { calls.Add(1); return socket.Response{} })
	defer control.TearDownTest()

	code, _, errOut := control.viaEnv("fixture-replace", string(midRunKey), "--repo", widgetsRepo, "--receipt", "rejected", "--review", "run/review.md")

	s.Equal(cli.ExitPaused, code, errOut)
	run, err := s.runs.FindByKey(s.Ctx, midRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
	s.True(run.PauseHit)
	s.Equal(domain.Phase("review"), run.Phase)
	s.Zero(calls.Load())
	s.Empty(s.steps.Running())
	s.Empty(s.waker.lines)
}

func (s *ResourceTestSuite) TestNativeCriticalRefusalRequiresFreshReadmissionAfterAnEarlierGrant() {
	s.Require().NoError(s.newStatus(s.guard, 3).Move(s.Ctx, midRunKey, "review"))
	s.Require().NoError(s.runs.SetPause(s.Ctx, midRunKey, domain.PauseLane, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, midRunKey, s.Clock.Now()))
	s.tick(calmDevice)
	s.Require().Equal(domain.PauseNone, s.pauses()[midRunKey])
	var calls atomic.Int32
	control := s.qaCLI(func(context.Context, socket.Request) socket.Response { calls.Add(1); return socket.Response{} })
	defer control.TearDownTest()
	args := []string{"fixture-replace", string(midRunKey), "--repo", widgetsRepo, "--receipt", "rejected", "--review", "run/review.md"}
	s.device.sample = criticalDevice
	code, _, errOut := control.viaEnv(args...)
	s.Require().Equal(cli.ExitPaused, code, errOut)
	s.device.sample = calmDevice
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 8 * gib / 10, Load1: 1, CPUs: 4}

	code, _, errOut = control.viaEnv(args...)

	s.Equal(cli.ExitPaused, code, errOut)
	s.Zero(calls.Load())
	s.Equal(domain.PauseLane, s.pauses()[midRunKey])
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
}

func (s *ResourceTestSuite) TestNativeQAStatusRetainsStatusPreconditionsBeforeQueueing() {
	for _, condition := range []string{"blocked", "ended", "loop cap"} {
		s.Run(condition, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.Require().NoError(child.newStatus(child.guard, 3).Move(child.Ctx, midRunKey, "review"))
			child.Require().NoError(child.runs.SetPause(child.Ctx, midRunKey, domain.PauseStep, nil, child.Clock.Now()))
			switch condition {
			case "blocked":
				child.Require().NoError(child.newStatus(child.guard, 3).Move(child.Ctx, midRunKey, "blocked"))
			case "ended":
				child.Require().NoError(child.runs.End(child.Ctx, midRunKey, child.Clock.Now()))
			case "loop cap":
				for range 3 { _, err := child.runs.IncLoop(child.Ctx, midRunKey, domain.LoopReview, child.Clock.Now()); child.Require().NoError(err) }
			}
			control := child.qaCLI(func(context.Context, socket.Request) socket.Response {
				child.Fail("a status refusal must not run a QA lifecycle handler")
				return socket.Response{}
			})
			defer control.TearDownTest()

			code, _, errOut := control.viaEnv("status", string(midRunKey), "qa")

			run, err := child.runs.FindByKey(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.Equal(domain.PauseStep, run.Pause)
			child.NotEqual(domain.Phase("qa"), run.Phase)
			if condition == "loop cap" {
				child.Equal(cli.ExitOK, code, errOut)
				child.Equal(domain.Phase("blocked"), run.Phase)
				loops, err := child.runs.Loops(child.Ctx, midRunKey)
				child.Require().NoError(err)
				child.Equal(4, loops[domain.LoopReview])
			} else {
				child.Equal(cli.ExitError, code, errOut)
			}
			child.Empty(child.steps.Running())
			child.Empty(child.waker.lines)
		})
	}
}

func (s *ResourceTestSuite) TestNativeQAQueueDoesNotInterruptNewerExecution() {
	for _, work := range []string{"proof", "tool"} {
		s.Run(work, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
			child.Require().Equal(socket.CodeOK, child.enterQA(newRunKey).Code)
			if work == "proof" {
				gate := child.runningGate(newRunKey)
				defer func() { child.steps.Stop(newRunKey); <-gate }()
			} else {
				child.startTool(newRunKey, 399)
			}
			child.Require().NoError(child.runs.SetPause(child.Ctx, midRunKey, domain.PauseStep, nil, child.Clock.Now()))
			var calls atomic.Int32
			control := child.qaCLI(func(context.Context, socket.Request) socket.Response { calls.Add(1); return socket.Response{} })
			defer control.TearDownTest()

			code, _, errOut := control.viaEnv("fixture-replace", string(midRunKey), "--repo", widgetsRepo, "--receipt", "rejected", "--review", "run/review.md")
			child.Equal(cli.ExitPaused, code, errOut)
			for range 3 { child.tick(calmDevice) }

			child.Equal(domain.PauseLane, child.pauses()[midRunKey])
			child.Equal(domain.PauseNone, child.pauses()[newRunKey])
			child.Zero(calls.Load())
			child.Empty(child.waker.lines)
			child.Empty(child.closer.closed)
			child.Empty(child.device.killed)
		})
	}
}

func (s *ResourceTestSuite) TestNativePlanningRequestClearsOrdinaryHoldWithoutExecutionAdmission() {
	for _, harness := range []string{"claude", "opencode"} {
		for _, phase := range []domain.Phase{"implementing", "planning"} {
			s.Run(fmt.Sprintf("%s/%s", harness, phase), func() {
				child := new(ResourceTestSuite)
				child.SetT(s.T())
				child.SetupTest()
				defer child.TearDownTest()
				child.projects.set(widgetsRepo, domain.MemoryQA, 2000)
				child.Require().Equal(socket.CodeOK, child.enterQA(oldRunKey).Code)
				child.Require().NoError(child.runs.SetPhase(child.Ctx, newRunKey, phase, child.Clock.Now()))
				child.Require().NoError(child.runs.SetRedBase(child.Ctx, newRunKey, domain.RedBase{
					Repo: widgetsRepo, BaseSHA: "contract", TestsSHA: "tests", TestIDs: []string{"assertion-red"}, QAFiles: []string{"qa/proof_test.go"},
				}, child.Clock.Now()))
				if harness == "claude" {
					child.Require().NoError(child.runs.SetAgentSession(child.Ctx, newRunKey, "saved-conversation", child.Clock.Now()))
				}
				_, err := child.runs.IncLoop(child.Ctx, newRunKey, domain.LoopGate, child.Clock.Now())
				child.Require().NoError(err)
				child.Require().NoError(child.runs.SetPause(child.Ctx, newRunKey, domain.PauseStep, nil, child.Clock.Now()))
				child.Require().NoError(child.runs.SetPauseHit(child.Ctx, newRunKey, child.Clock.Now()))
				before, err := child.runs.FindByKey(child.Ctx, newRunKey)
				child.Require().NoError(err)
				proofs, err := child.runs.Repos(child.Ctx, newRunKey)
				child.Require().NoError(err)
				child.device.sample = busyDevice
				control := child.planningCLI()
				defer control.TearDownTest()
				env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}

				code, _, errOut := control.cliRun(env, control.workspace, "status", string(newRunKey), "planning")

				child.Require().Equal(cli.ExitOK, code, errOut)
				after, err := child.runs.FindByKey(child.Ctx, newRunKey)
				child.Require().NoError(err)
				child.Equal(domain.Phase("planning"), after.Phase)
				child.Equal(domain.PauseNone, after.Pause)
				child.False(after.PauseHit)
				child.Equal(before.SessionID, after.SessionID)
				child.Equal(before.AgentSession, after.AgentSession)
				child.Equal(before.WorktreeBase, after.WorktreeBase)
				child.Equal(before.Priority, after.Priority)
				stored, err := child.runs.Repos(child.Ctx, newRunKey)
				child.Require().NoError(err)
				child.Equal(proofs, stored)
				loops, err := child.runs.Loops(child.Ctx, newRunKey)
				child.Require().NoError(err)
				child.Equal(map[domain.Loop]int{domain.LoopGate: 1}, loops)
				child.Empty(child.waker.lines)
				child.Empty(child.closer.closed)
				child.Empty(child.device.continued)
				child.Equal(socket.CodeOK, child.enterQA(midRunKey).Code, "planning must not take the second QA reservation")
				child.tests.set(true)
				code, _, errOut = control.cliRun(env, before.WorktreeBase, "status", string(newRunKey), "planning")
				child.Equal(cli.ExitOK, code, errOut)
				started := false
				resp := child.lane(func(context.Context, socket.Request) socket.Response {
					started = true
					return socket.Response{}
				})(child.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(newRunKey)})
				child.Equal(socket.CodePaused, resp.Code)
				child.False(started, "model-only admission must not authorize local execution")
			})
		}
	}
}

func (s *ResourceTestSuite) TestNativePlanningRequestReleasesIdleExecutionWaits() {
	for _, harness := range []string{"claude", "opencode"} {
		for _, pause := range []domain.Pause{domain.PauseParked, domain.PauseLane, domain.PauseTest, domain.PauseNone} {
			s.Run(fmt.Sprintf("%s/%s", harness, pause), func() {
				child := new(ResourceTestSuite)
				child.SetT(s.T())
				child.SetupTest()
				defer child.TearDownTest()
				child.projects.set(widgetsRepo, domain.MemoryQA, 2000)
				child.Require().NoError(child.runs.SetPhase(child.Ctx, newRunKey, "qa", child.Clock.Now()))
				if harness == "claude" {
					child.Require().NoError(child.runs.SetAgentSession(child.Ctx, newRunKey, "saved-conversation", child.Clock.Now()))
				}
				if pause == domain.PauseNone {
					child.Require().NoError(child.runs.SetPause(child.Ctx, newRunKey, domain.PauseLane, nil, child.Clock.Now()))
					child.tick(calmDevice)
					child.Require().Equal(domain.PauseNone, child.pauses()[newRunKey])
				} else {
					child.Require().NoError(child.runs.SetPause(child.Ctx, newRunKey, pause, nil, child.Clock.Now()))
					child.Require().NoError(child.runs.SetPauseHit(child.Ctx, newRunKey, child.Clock.Now()))
				}
				child.Require().NoError(child.runs.SetRedBase(child.Ctx, newRunKey, domain.RedBase{
					Repo: widgetsRepo, BaseSHA: "contract", TestsSHA: "tests", TestIDs: []string{"assertion-red"}, QAFiles: []string{"qa/proof_test.go"},
				}, child.Clock.Now()))
				child.Require().Equal(socket.CodeOK, child.enterQA(oldRunKey).Code)
				proof := child.runningGate(oldRunKey)
				defer func() { child.steps.Stop(oldRunKey); <-proof }()
				child.tests.set(true)
				owner, held, err := child.tests.Current()
				child.Require().NoError(err)
				child.Require().True(held)
				before, err := child.runs.FindByKey(child.Ctx, newRunKey)
				child.Require().NoError(err)
				stored, err := child.runs.Repos(child.Ctx, newRunKey)
				child.Require().NoError(err)
				child.device.sample = busyDevice
				control := child.qaCLI(func(context.Context, socket.Request) socket.Response {
					child.Fail("model-only admission must not start a local proof")
					return socket.Response{}
				})
				defer control.TearDownTest()
				env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}

				code, _, errOut := control.cliRun(env, control.workspace, "status", string(newRunKey), "planning")

				child.Require().Equal(cli.ExitOK, code, errOut)
				after, err := child.runs.FindByKey(child.Ctx, newRunKey)
				child.Require().NoError(err)
				child.Equal(domain.Phase("planning"), after.Phase)
				child.Equal(domain.PauseNone, after.Pause)
				child.False(after.PauseHit)
				child.Equal(before.SessionID, after.SessionID)
				child.Equal(before.AgentSession, after.AgentSession)
				child.Equal(before.WorktreeBase, after.WorktreeBase)
				child.Equal(before.Priority, after.Priority)
				again, err := child.runs.Repos(child.Ctx, newRunKey)
				child.Require().NoError(err)
				child.Equal(stored, again)
				if pause.SessionClosed() {
					child.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, child.waker.lines)
				} else {
					child.Empty(child.waker.lines)
				}
				code, _, errOut = control.cliRun(env, before.WorktreeBase, "status", string(newRunKey), "planning")
				child.Equal(cli.ExitOK, code, errOut)
				if pause.SessionClosed() { child.Len(child.waker.lines, 1) }
				code, _, errOut = control.cliRun(env, before.WorktreeBase, "gate", string(newRunKey), "--repo", widgetsRepo, "--sha", "abcdef0")
				child.Equal(cli.ExitPaused, code, errOut)
				current, stillHeld, err := child.tests.Current()
				child.Require().NoError(err)
				child.True(stillHeld)
				child.Equal(owner, current)
				child.Equal([]domain.IssueKey{oldRunKey}, child.steps.Running())
				child.Empty(child.device.killed)
				child.Empty(child.device.stopped)
				child.Empty(child.closer.closed)
				child.tests.set(false)
				child.device.sample = calmDevice
				child.device.sample.MemAvailable = 8*gib
				child.Equal(socket.CodeOK, child.enterQA(midRunKey).Code, "planning must release its unused QA grant")
			})
		}
	}
}

func (s *ResourceTestSuite) TestNativePlanningWakeFailureRemainsRetryable() {
	s.Require().NoError(s.runs.SetPause(s.Ctx, newRunKey, domain.PauseParked, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, newRunKey, s.Clock.Now()))
	s.waker.err = errors.New("temporary inbox delivery failure")
	control := s.planningCLI()
	defer control.TearDownTest()

	code, _, errOut := control.viaEnv("status", string(newRunKey), "planning")

	s.Equal(cli.ExitError, code, errOut)
	after, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("planning"), after.Phase)
	s.Equal(domain.PauseParked, after.Pause)
	s.True(after.PauseHit)
	s.Empty(s.waker.lines)
	s.waker.err = nil
	code, _, errOut = control.viaEnv("status", string(newRunKey), "planning")
	s.Equal(cli.ExitOK, code, errOut)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.Empty(s.device.killed)
	s.Empty(s.closer.closed)
}

func (s *ResourceTestSuite) TestOwnerStartupKeepsModelOnlyPlanningAndTodoAvailable() {
	for _, phase := range []domain.Phase{"planning", "todo"} {
		s.Run(string(phase), func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.Require().NoError(child.runs.End(child.Ctx, oldRunKey, child.Clock.Now()))
			child.Require().NoError(child.runs.End(child.Ctx, midRunKey, child.Clock.Now()))
			child.Require().NoError(child.runs.SetPhase(child.Ctx, newRunKey, phase, child.Clock.Now()))
			slot := child.ownerTest()
			child.projects.set(widgetsRepo, domain.MemoryTestStartup, heavyQA)
			child.device.sample = midDevice

			child.Require().NoError(child.watch.ForTest(child.Ctx))
			for range 2 { child.tick(midDevice) }

			child.Equal(domain.PauseNone, child.pauses()[newRunKey])
			run, err := child.runs.FindByKey(child.Ctx, newRunKey)
			child.Require().NoError(err)
			child.Equal(phase, run.Phase)
			current, held, err := child.tests.Current()
			child.Require().NoError(err)
			child.True(held)
			child.Equal(slot, current)
			child.Empty(child.device.killed)
			child.Empty(child.device.stopped)
			child.Empty(child.closer.closed)
			child.Equal(socket.CodePaused, child.enterQA(newRunKey).Code)
		})
	}
}

func (s *ResourceTestSuite) TestNativePlanningRequestCannotRelabelProtectedExecution() {
	for _, reason := range []string{"frozen", "owner test", "lane wait", "QA proof", "QA grant", "running proof", "local tool"} {
		s.Run(reason, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			switch reason {
			case "frozen":
				child.tick(criticalDevice)
			case "owner test":
				child.tests.set(true)
				child.device.sample = midDevice
				child.Require().NoError(child.watch.ForTest(child.Ctx))
			case "lane wait":
				child.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
				child.Require().Equal(socket.CodeOK, child.enterQA(oldRunKey).Code)
				child.Require().Equal(socket.CodePaused, child.enterQA(newRunKey).Code)
			case "QA proof":
				child.Require().Equal(socket.CodeOK, child.enterQA(newRunKey).Code)
				gate := child.runningGate(newRunKey)
				defer func() { child.steps.Stop(newRunKey); <-gate }()
			case "QA grant":
				child.Require().NoError(child.runs.SetPause(child.Ctx, newRunKey, domain.PauseLane, nil, child.Clock.Now()))
				child.tick(calmDevice)
			case "running proof":
				gate := child.runningGate(newRunKey)
				defer func() { child.steps.Stop(newRunKey); <-gate }()
			case "local tool":
				child.startTool(newRunKey, 399)
			}
			if reason == "owner test" || reason == "lane wait" || reason == "QA grant" {
				child.startTool(newRunKey, 399)
			}
			before, err := child.runs.FindByKey(child.Ctx, newRunKey)
			child.Require().NoError(err)
			stopped := append([]int(nil), child.device.stopped...)
			killed := append([]int(nil), child.device.killed...)
			child.device.sample = calmDevice
			if reason == "frozen" { child.device.sample.MemTotal, child.device.sample.MemAvailable = 0, 0 }
			control := child.planningCLI()
			defer control.TearDownTest()

			code, _, errOut := control.viaEnv("status", string(newRunKey), "planning")

			child.Equal(cli.ExitPaused, code, errOut)
			after, err := child.runs.FindByKey(child.Ctx, newRunKey)
			child.Require().NoError(err)
			child.Equal(before.Phase, after.Phase)
			child.Equal(before.Pause, after.Pause)
			child.Equal(before.PausedPIDs, after.PausedPIDs)
			child.Equal(before.SessionID, after.SessionID)
			child.Equal(stopped, child.device.stopped)
			child.Equal(killed, child.device.killed)
			child.Empty(child.device.continued)
			if before.Pause != domain.PauseNone {
				child.True(after.PauseHit, "a refused planning request must retain its normal wake obligation")
			}
		})
	}
}

func (s *ResourceTestSuite) TestNativePlanningRequestKeepsAnAttachedProofUntilCompletion() {
	s.Require().Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	base := s.T().TempDir()
	s.Require().NoError(s.runs.SetSession(s.Ctx, newRunKey, "saved-session", base, s.Clock.Now()))
	reader, writer, err := os.Pipe()
	s.Require().NoError(err)
	defer func() { s.NoError(reader.Close()) }()
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { s.NoError(writer.Close()) }) }
	defer finish()
	started := make(chan int, 1)
	answer := make(chan socket.Response, 1)
	done := make(chan struct{})
	proof := s.lane(func(ctx context.Context, _ socket.Request) socket.Response {
		command := exec.CommandContext(ctx, "sh", "-c", "read line || exit 0")
		command.Dir = base
		command.Stdin = reader
		if err := command.Start(); err != nil {
			return socket.Response{Code: socket.CodeError, Error: err.Error()}
		}
		started <- command.Process.Pid
		if err := command.Wait(); err != nil {
			return socket.Response{Code: socket.CodeError, Error: err.Error()}
		}
		return socket.Response{}
	})
	go func() {
		defer close(done)
		answer <- proof(s.Ctx, socket.Request{Verb: socket.VerbGate, Key: string(newRunKey)})
	}()
	defer func() { finish(); <-done }()
	var pid int
	select {
	case pid = <-started:
	case resp := <-answer:
		s.FailNow("attached proof did not start", resp.Error)
	}
	owned, err := proc.New().Under(s.Ctx, base)
	s.Require().NoError(err)
	s.Require().Contains(owned, pid)
	tools, err := proc.New().Tools(s.Ctx, base)
	s.Require().NoError(err)
	s.Require().Empty(tools, "the proof is attached, not a detached tool")
	control := s.planningCLI()
	defer control.TearDownTest()

	code, _, errOut := control.viaEnv("status", string(newRunKey), "planning")

	s.Equal(cli.ExitPaused, code, errOut)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("qa"), run.Phase)
	s.Equal([]domain.IssueKey{newRunKey}, s.steps.Running())
	owned, err = proc.New().Under(s.Ctx, base)
	s.Require().NoError(err)
	s.Contains(owned, pid, "planning refusal must preserve the running child")
	finish()
	s.Equal(socket.CodeOK, (<-answer).Code)
	s.Empty(s.steps.Running())
	code, _, errOut = control.viaEnv("status", string(newRunKey), "planning")
	s.Equal(cli.ExitOK, code, errOut)
}

func (s *ResourceTestSuite) TestNativeCompletedQAReturnToPlanningPreservesLaneOrder() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Require().Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	control := s.planningCLI()
	defer control.TearDownTest()

	code, _, errOut := control.viaEnv("status", string(newRunKey), "planning")

	s.Require().Equal(cli.ExitOK, code, errOut)
	s.Empty(s.waker.lines)
	s.tick(calmDevice)
	s.Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code, "model-only planning cannot take the older waiter's QA allocation")
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(domain.PauseLane, s.pauses()[newRunKey])
}

func (s *ResourceTestSuite) TestNativePlanningRequestCriticalEmergencyRetainsARecoveryWake() {
	s.device.sample = criticalDevice
	control := s.planningCLI()
	defer control.TearDownTest()

	code, _, errOut := control.viaEnv("status", string(newRunKey), "planning")

	s.Equal(cli.ExitPaused, code, errOut)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("implementing"), run.Phase)
	s.Equal(domain.PauseFrozen, run.Pause)
	s.True(run.PauseHit)
	s.Equal([]int{301, 302}, s.device.stopped)
	s.tick(calmDevice)
	s.tick(calmDevice)
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.ElementsMatch([]int{301, 302}, s.device.continued)
	code, _, errOut = control.viaEnv("status", string(newRunKey), "planning")
	s.Equal(cli.ExitOK, code, errOut)
}

func (s *ResourceTestSuite) TestNativePlanningRequestPreservesStatusPreconditions() {
	for _, reason := range []string{"ended", "blocked", "open ask"} {
		s.Run(reason, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.Require().NoError(child.runs.SetPause(child.Ctx, newRunKey, domain.PauseStep, nil, child.Clock.Now()))
			switch reason {
			case "ended":
				child.Require().NoError(child.runs.End(child.Ctx, newRunKey, child.Clock.Now()))
			case "blocked":
				child.Require().NoError(child.runs.SetPhase(child.Ctx, newRunKey, "blocked", child.Clock.Now()))
			case "open ask":
				_, err := child.asks.Create(child.Ctx, repository.CreateAskData{IssueKey: newRunKey, Question: "Product decision?", Now: child.Clock.Now()})
				child.Require().NoError(err)
			}
			control := child.planningCLI()
			defer control.TearDownTest()

			code, _, errOut := control.viaEnv("status", string(newRunKey), "planning")

			run, err := child.runs.FindByKey(child.Ctx, newRunKey)
			child.Require().NoError(err)
			if reason == "open ask" {
				child.Equal(cli.ExitOK, code, errOut)
				child.Equal(domain.Phase("planning"), run.Phase)
				child.Equal(domain.PauseNone, run.Pause)
				ask, err := child.asks.FindOpen(child.Ctx, newRunKey)
				child.Require().NoError(err)
				child.Equal(newRunKey, ask.IssueKey)
			} else {
				child.Equal(cli.ExitError, code, errOut)
				child.NotEqual(domain.Phase("planning"), run.Phase)
				child.Equal(domain.PauseStep, run.Pause)
			}
			child.Empty(child.stateChanges())
			child.Empty(child.waker.lines)
		})
	}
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

func (s *ResourceTestSuite) TestAnIdleRunInQAYieldsTheLaneToAWaitingRun() {
	// fails when a qa run that waits on the control room with no live process holds the lane for hours
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.tick(calmDevice)
	s.Clock.Advance(31 * time.Minute)

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: ""}, s.pauses())
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code, "the idle run takes its place in the lane order again")
}

func (s *ResourceTestSuite) TestARunInQAWithALiveProcessKeepsTheLane() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.device.execution = map[string][]int{fmt.Sprintf("/runs/%s", oldRunKey): {105}}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.tick(calmDevice)
	s.Clock.Advance(31 * time.Minute)

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: domain.PauseLane}, s.pauses())
	s.Empty(s.waker.lines)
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
	s.Equal(socket.CodeOK, s.enterQA(midRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.setProduct(newRunKey, "gadgets")
	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code, "configured priority must not bypass memory admission")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, midRunKey, "review", s.Clock.Now()))

	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseLane, midRunKey: domain.PauseParked, newRunKey: ""}, s.pauses())
}

func (s *ResourceTestSuite) TestProjectCompletionBarrierOverridesSpareMemory() {
	// project completion replaces cross-project memory filling, even on a calm device.
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.projects.set(gadgetsRepo, domain.MemoryQA, heavyQA)
	s.setProduct(newRunKey, "gadgets")

	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Equal(domain.PauseLane, s.pauses()[oldRunKey])
}

func (s *ResourceTestSuite) TestProjectCompletionBarrierKeepsUnfinishedWaitsAndReleasesOnlyAfterCompletion() {
	// a PR, dependency or technical wait cannot release a higher unfinished project.
	for _, phase := range []domain.Phase{"planning", "pr", "blocked", "implementing"} {
		s.Run(string(phase), func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.schedulingRuns([]domain.Run{
				{IssueKey: "ACM-90", Product: "gadgets", Phase: phase},
				{IssueKey: "ACM-91", Product: "gadgets", Phase: "pr"},
				{IssueKey: "ACM-92"},
			})
			child.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
			child.Equal(socket.CodePaused, child.enterQA("ACM-92").Code)
			child.Require().NoError(child.watch.MovePlanning(child.Ctx, "ACM-92"))
			run, err := child.runs.FindByKey(child.Ctx, "ACM-92")
			child.Require().NoError(err)
			child.Equal(domain.Phase("planning"), run.Phase)
			child.Equal(domain.PauseNone, run.Pause)
			child.Equal(socket.CodePaused, child.enterQA("ACM-92").Code)
			child.Require().NoError(child.runs.End(child.Ctx, "ACM-90", child.Clock.Now()))
			child.tick(calmDevice)
			child.Equal(socket.CodePaused, child.enterQA("ACM-92").Code)
			child.Require().NoError(child.runs.End(child.Ctx, "ACM-91", child.Clock.Now()))
			child.tick(calmDevice)
			child.Equal(socket.CodeOK, child.enterQA("ACM-92").Code, "configured empty highest projects do not hold execution")
		})
	}
}

func (s *ResourceTestSuite) TestProjectCompletionBarrierParksOnlyAtASafeCheckpointWithoutAHigherQAWaiter() {
	// spare capacity cannot keep lower execution after its current local tool finishes.
	for _, higher := range []string{"pr", "qa"} {
		s.Run(higher, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.Require().Equal(socket.CodeOK, child.enterQA(oldRunKey).Code)
			child.device.execution = map[string][]int{"/runs/ACM-1": {199}}
			child.setProduct(newRunKey, "gadgets")
			child.setPhase(midRunKey, "planning")
			sample := calmDevice
			if higher == "qa" {
				sample = midDevice
				child.device.sample = sample
				child.Require().Equal(socket.CodePaused, child.enterQA(newRunKey).Code)
			} else {
				child.setPhase(newRunKey, "pr")
			}
			child.tick(sample)
			child.Equal(domain.PauseStep, child.pauses()[oldRunKey])
			child.Empty(child.device.killed)
			child.Empty(child.closer.closed)
			child.device.execution["/runs/ACM-1"] = nil
			child.tick(sample)
			child.Equal(domain.PauseParked, child.pauses()[oldRunKey])
			child.Equal([]string{"sess-ACM-1"}, child.closer.closed)
			child.Equal(domain.PauseNone, child.pauses()[midRunKey], "model-only planning stays active")
			if higher == "qa" { child.Equal(socket.CodeOK, child.enterQA(newRunKey).Code) }
		})
	}
}

func (s *ResourceTestSuite) TestProjectCompletionBarrierRevokesUnusedGrantAndSurvivesWatchRestart() {
	// an unused grant is not permission to bypass a newly higher unfinished project.
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "qa", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPause(s.Ctx, oldRunKey, domain.PauseLane, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, oldRunKey, s.Clock.Now()))
	s.tick(calmDevice)
	s.Require().Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.setProduct(newRunKey, "gadgets")
	s.setPhase(newRunKey, "blocked")
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	restarted := usecase.NewResourceWatch(usecase.ResourceWatchData{
		Limits: testLimits, Projects: s.projects, Sampler: s.device, Processes: s.device, Runs: s.runs,
		Waker: s.waker, Tests: s.tests, Steps: s.steps, Sessions: s.closer, Guard: s.guard, Now: s.Clock.Now,
	})
	release, err := restarted.Enter(s.Ctx, oldRunKey)
	if release != nil { release() }
	s.ErrorIs(err, usecase.ErrLaneBusy)
	s.Equal(domain.PauseLane, s.pauses()[oldRunKey])
}

func (s *ResourceTestSuite) TestProjectCompletionBarrierPausesAPlanningRedProofUntilTheHigherProjectEnds() {
	// a red proof refused by the project barrier exited 1, so no resume came for the lane wait.
	s.setPhase(oldRunKey, "planning")
	s.setProduct(newRunKey, "gadgets")
	s.setPhase(newRunKey, "pr")
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	status := usecase.NewStatus(usecase.StatusData{
		Registry: testRegistry(), Projects: s.projects, Runs: s.runs, Asks: s.asks, Guard: s.guard,
		Linear: linear.NewClient(s.linear.URL(), "k", nil), Slack: slackpost.NewPoster(s.slack.API()),
		LoopCap: 3, Waker: s.waker, Now: s.Clock.Now,
	})
	reds := 0
	red := socket.InitialProofStage(status, s.runs, socket.QALane(s.watch, s.steps, s.runs, s.guard, s.Clock.Now,
		func(context.Context, socket.Request) socket.Response { reds++; return socket.Response{} }))
	control := new(CLISuite)
	control.SetT(s.T())
	control.SetupTest()
	defer control.TearDownTest()
	mux := socket.NewMux()
	mux.Register(socket.VerbRed, red)
	control.start(mux)
	env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath}

	code, _, errOut := control.cliRun(env, control.workspace, "red", string(oldRunKey), "--repo", widgetsRepo, "--sha", "abc123")
	s.Equal(cli.ExitPaused, code, errOut)
	s.Contains(errOut, "End the turn now")
	s.Equal(0, reds)
	s.Equal(domain.PauseLane, s.pauses()[oldRunKey])

	s.Require().NoError(s.runs.End(s.Ctx, newRunKey, s.Clock.Now()))
	s.tick(calmDevice)
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.Contains(strings.Join(s.waker.lines, "\n"), fmt.Sprintf("%s: autopilot resumed %s", oldRunKey, oldRunKey))
	code, _, errOut = control.cliRun(env, control.workspace, "red", string(oldRunKey), "--repo", widgetsRepo, "--sha", "abc123")
	s.Equal(cli.ExitOK, code, errOut)
	s.Equal(1, reds)
}

func (s *ResourceTestSuite) TestProjectCompletionBarrierGuardsStatusAndOwnerResumeAcrossHarnesses() {
	// transitions and owner resumes must not bypass the barrier or consume a resume attempt.
	for _, harness := range []string{"claude", "opencode", "antigravity"} {
		s.Run(harness, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.setProduct(newRunKey, "gadgets")
			child.setPhase(newRunKey, "pr")
			status := usecase.NewStatus(usecase.StatusData{
				Registry: testRegistry(), Projects: child.projects, Runs: child.runs, Asks: child.asks, Guard: child.guard,
				Linear: linear.NewClient(child.linear.URL(), "k", nil), Slack: slackpost.NewPoster(child.slack.API()),
				LoopCap: 3, Waker: child.waker, Now: child.Clock.Now,
			})
			control := new(CLISuite)
			control.SetT(child.T())
			control.SetupTest()
			defer control.TearDownTest()
			mux := socket.NewMux()
			mux.Register(socket.VerbStatus, socket.PlanningStatus(child.watch, socket.QALane(child.watch, child.steps, child.runs, child.guard, child.Clock.Now, socket.NewStatusHandler(status))))
			mux.Register(socket.VerbResume, socket.NewResumeHandler(status))
			control.start(mux)
			env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}
			for _, phase := range []string{"implementing", "qa", "review"} {
				child.Require().NoError(child.runs.SetPause(child.Ctx, oldRunKey, domain.PauseNone, nil, child.Clock.Now()))
				code, _, errOut := control.cliRun(env, control.workspace, "status", string(oldRunKey), phase)
				child.Equal(cli.ExitPaused, code, errOut)
			}
			child.Require().NoError(child.runs.SetPhase(child.Ctx, midRunKey, "qa", child.Clock.Now()))
			child.Require().NoError(child.runs.SetPhase(child.Ctx, midRunKey, "blocked", child.Clock.Now()))
			before, err := child.runs.Loops(child.Ctx, midRunKey)
			child.Require().NoError(err)
			code, _, errOut := control.cliRun(env, control.workspace, "resume", string(midRunKey))
			child.Equal(cli.ExitPaused, code, errOut)
			after, err := child.runs.Loops(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.Equal(before, after)
			run, err := child.runs.FindByKey(child.Ctx, midRunKey)
			child.Require().NoError(err)
			child.Equal(domain.Phase("blocked"), run.Phase)
			child.Empty(child.waker.lines)
		})
	}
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

func (s *ResourceTestSuite) TestNativeConfiguredPriorityPreservesRunningProofUntilSafeCompletion() {
	for _, harness := range []string{"claude", "opencode", "antigravity"} {
		for _, priority := range []string{"project", "issue"} {
			for _, measured := range []bool{true, false} {
				for _, verb := range []string{socket.VerbRed, socket.VerbGate} {
					s.Run(fmt.Sprintf("%s/%s/measured=%t/%s", harness, priority, measured, verb), func() {
						child := new(ResourceTestSuite)
						child.SetT(s.T())
						child.SetupTest()
						defer child.TearDownTest()
						child.setPhase(midRunKey, "planning")
						if measured {
							child.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
							child.projects.set(gadgetsRepo, domain.MemoryQA, heavyQA)
						}
						if priority == "issue" {
							child.Require().NoError(child.runs.SetPriority(child.Ctx, newRunKey, domain.PriorityUrgent, child.Clock.Now()))
						}
						started := make(chan context.Context, 1)
						finish := make(chan struct{})
						var once sync.Once
						release := func() { once.Do(func() { close(finish) }) }
						var waiterCalls atomic.Int32
						control := child.qaCLI(func(ctx context.Context, req socket.Request) socket.Response {
							if req.Key == string(newRunKey) {
								waiterCalls.Add(1)
								return socket.Response{Output: "waiter admitted"}
							}
							started <- ctx
							select {
							case <-finish:
								return socket.Response{Output: "proof finished"}
							case <-ctx.Done():
								return socket.Response{Code: socket.CodeError, Error: ctx.Err().Error()}
							}
						})
						defer control.TearDownTest()
						env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}
						result, done := make(chan int, 1), make(chan struct{})
						go func() {
							defer close(done)
							code, _, _ := control.cliRun(env, control.workspace, verb, string(oldRunKey), "--repo", widgetsRepo, "--sha", "proof")
							result <- code
						}()
						defer func() { release(); <-done }()
						var active context.Context
						select {
						case active = <-started:
						case code := <-result:
							child.FailNow("proof did not start", "exit %d", code)
						case <-time.After(10 * time.Second):
							child.FailNow("proof did not reach its execution barrier")
						}
						if priority == "project" { child.setProduct(newRunKey, "gadgets") }
						child.device.sample = midDevice
						args := []string{verb, string(newRunKey), "--repo", widgetsRepo, "--sha", "waiting-proof"}
						code, _, errOut := control.cliRun(env, control.workspace, args...)
						child.Require().Equal(cli.ExitPaused, code, errOut)

						for range 3 { child.tick(midDevice) }

						child.Require().NoError(active.Err(), "configured priority cancelled an admitted proof")
						child.Equal([]domain.IssueKey{oldRunKey}, child.steps.Running())
						child.Equal(domain.PauseNone, child.pauses()[oldRunKey])
						child.Equal(domain.PauseLane, child.pauses()[newRunKey])
						child.Empty(child.closer.closed)
						child.Empty(child.device.killed)
						child.Empty(child.device.stopped)
						child.Zero(waiterCalls.Load())
						code, _, errOut = control.cliRun(env, control.workspace, args...)
						child.Equal(cli.ExitPaused, code, errOut)
						release()
						select {
						case code = <-result:
							child.Require().Equal(cli.ExitOK, code)
						case <-time.After(10 * time.Second):
							child.FailNow("proof did not complete normally")
						}
						child.Empty(child.steps.Running())
						for range 2 { child.tick(midDevice) }
						code, out, errOut := control.cliRun(env, control.workspace, args...)
						child.Equal(cli.ExitOK, code, errOut)
						child.Contains(out, "waiter admitted")
						child.Equal(int32(1), waiterCalls.Load())
					})
				}
			}
		}
	}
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

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: domain.PauseTest, midRunKey: domain.PauseTest, newRunKey: domain.PauseTest}, s.pauses())
	s.ElementsMatch([]int{101, 102, 201, 202, 301, 302}, s.device.killed)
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
	s.confirmOwnerReady()
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
}

func (s *ResourceTestSuite) TestAnUnmeasuredOwnersTestThatFitsLeavesTheQARunsAlone() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: "", newRunKey: ""}, s.pauses())
	s.confirmOwnerReady()
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
}

func (s *ResourceTestSuite) TestAnOwnersTestStopsARedProofOutsideQA() {
	gate := s.runningGate(newRunKey)
	s.device.sample = midDevice
	s.tests.set(true)

	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.Equal(socket.CodePaused, (<-gate).Code)
	s.Equal(domain.PauseTest, s.pauses()[newRunKey])
	s.ElementsMatch([]string{"sess-ACM-1", "sess-ACM-2", "sess-ACM-3"}, s.closer.closed)
}

func (s *ResourceTestSuite) TestNoRunEntersQAWhileAnUnmeasuredOwnersTestTakesTheMemory() {
	s.device.sample = midDevice
	s.tests.set(true)

	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestARunEntersQABesideConfirmedRuntimeWhenTheMemoryCoversBoth() {
	s.tests.set(true)
	s.confirmOwnerReady()

	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
}

// fails when the restarted session of a run that the lane resumed beside an owner's test counts twice: once in the
// available memory and once in its full QA figure, so its admission is refused and the run is parked again.
func (s *ResourceTestSuite) TestAResumedRunBesideAnOwnersTestIsAdmittedOnceItsSessionStartsAgain() {
	const sessionMB, availableMB = 400, 2400
	s.projects.set(widgetsRepo, domain.MemoryQA, 1024)
	s.ownerTest()
	s.confirmOwnerReady()
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "qa", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPause(s.Ctx, oldRunKey, domain.PauseTest, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, oldRunKey, s.Clock.Now()))
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: availableMB << 20, Load1: 1, CPUs: 4})
	s.Require().Equal([]string{"ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)

	s.device.memory[101], s.device.memory[102] = sessionMB/2<<20, sessionMB/2<<20
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: (availableMB - sessionMB) << 20, Load1: 1, CPUs: 4})
	resp := s.enterQA(oldRunKey)

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.NotContains(s.closer.closed, "sess-ACM-1")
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
	s.Equal(domain.PauseTest, s.pauses()[oldRunKey], "QA rejoins the common queue after non-QA restoration")
	s.ElementsMatch([]string{"ACM-2: autopilot resumed ACM-2: continue the run", "ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.tick(busyDevice)

	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.ElementsMatch([]string{"ACM-1: autopilot resumed ACM-1: continue the run", "ACM-2: autopilot resumed ACM-2: continue the run", "ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
}

func (s *ResourceTestSuite) TestAnOwnersTestAloneStoresItsMeasuredMemory() {
	slot := s.ownerTest()
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 512 << 20}
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: 5*gib + gib/2, Load1: 1, CPUs: 4})
	s.device.memory[701] = 20 << 20
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.tests.set(false)

	s.tick(calmDevice)

	s.Equal([]string{"widgets-app test startup PSS 512", "widgets-app test runtime PSS 32"}, s.projects.stored)
	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTest))
}

func (s *ResourceTestSuite) TestAnOwnersTestBesideAQAStepStoresItsOwnMemory() {
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.memory = map[int]uint64{101: 100 << 20, 701: 512 << 20}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.tick(calmDevice)
	slot := s.ownerTest()
	s.device.pids[testCheckoutDir] = []int{701}
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.device.memory[101] = 400 << 20
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: 6*gib - (300+512)<<20, Load1: 1, CPUs: 4})
	s.device.memory[701] = 20 << 20
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.tests.set(false)

	s.tick(calmDevice)

	s.Equal([]string{"widgets-app test startup PSS 512", "widgets-app test runtime PSS 32"}, s.projects.stored)
}

func (s *ResourceTestSuite) TestOwnersMemoryNeverUsesUnrelatedHostOrAgentGrowth() {
	const dir = "/tests/widgets-app"
	s.tests.slot = domain.TestSlot{Workspace: "acme", Repo: widgetsRepo, Dir: dir, At: s.Clock.Now()}
	s.tests.held = true
	s.device.pids[dir] = []int{701}
	s.device.memory = map[int]uint64{701: 64 << 20, 999: 4 * gib}
	s.Require().NoError(s.watch.ForTest(s.Ctx))

	s.tick(midDevice)
	s.device.memory[701] = 20 << 20
	s.Require().NoError(s.watch.TestReady(s.Ctx, s.tests.slot))
	s.tests.held = false
	s.tick(calmDevice)

	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTest), "host memory changes must not overwrite the legacy budget")
	s.Equal(64, s.projects.Figure(widgetsRepo, domain.MemoryTestStartup))
	s.Equal(32, s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
}

func (s *ResourceTestSuite) ownerTest() domain.TestSlot {
	s.tests.slot = domain.TestSlot{Workspace: "acme", Repo: widgetsRepo, Dir: testCheckoutDir, At: s.Clock.Now()}
	s.tests.held = true
	return s.tests.slot
}

func (s *ResourceTestSuite) confirmOwnerReady() {
	if s.device.memory == nil { s.device.memory = map[int]uint64{} }
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory[701] = 20 << 20
	s.Require().NoError(s.watch.TestReady(s.Ctx, s.tests.slot))
}

func (s *ResourceTestSuite) TestStartupReservesTheLegacyBudgetUntilExplicitReadiness() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 64 << 20}
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1640 << 20, Load1: 1, CPUs: 4}

	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTestStartup))
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))

	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(measuredTest, s.projects.Figure(widgetsRepo, domain.MemoryTest))
	s.Equal(64, s.projects.Figure(widgetsRepo, domain.MemoryTestStartup))
	s.Equal(slot.At, s.tests.slot.At)
	s.Equal(slot.At.Add(time.Hour), s.tests.slot.ExpiresAt())
}

func (s *ResourceTestSuite) TestReadyRuntimeDoesNotDoubleCountResidentMemory() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.pids[testCheckoutDir] = []int{701, 701, 702}
	s.device.memory = map[int]uint64{701: 48 << 20, 702: 48 << 20}
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1368 << 20, Load1: 1, CPUs: 4}

	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code, "140 MiB free covers 100 MiB QA plus 32 MiB runtime headroom")
	s.Equal(128, s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTestStartup), "readiness after a restart proves no startup peak")
}

func (s *ResourceTestSuite) TestRuntimeMeasurementFailureRestoresTheConservativeReservation() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 64 << 20}
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1640 << 20, Load1: 1, CPUs: 4}
	s.device.memoryErr = errors.New("PSS unavailable")

	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Equal(128, s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
	s.device.memoryErr = nil
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestUnreadableProcessScopeNeverPublishesAPhaseMeasurement() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.device.underErr = errors.New("process scope unavailable")

	s.Require().Error(s.watch.TestReady(s.Ctx, slot))
	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTestStartup))
	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
	s.Equal(measuredTest, s.projects.Figure(widgetsRepo, domain.MemoryTest))
}

func (s *ResourceTestSuite) TestRuntimeCreditsOnlyTheProcessesThatRemainAlive() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.pids[testCheckoutDir] = []int{701, 702}
	s.device.memory = map[int]uint64{701: 48 << 20, 702: 48 << 20}
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1368 << 20, Load1: 1, CPUs: 4}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.device.pids[testCheckoutDir] = []int{701}

	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Equal(128, s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
}

func (s *ResourceTestSuite) TestAnUncertainStartupNeverReplacesTheLegacyBudget() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 256 << 20}
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.device.memoryErr = errors.New("PSS unavailable")
	s.tick(calmDevice)
	s.device.memoryErr = nil
	s.device.memory[701] = 20 << 20
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))

	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTestStartup))
	s.Equal(measuredTest, s.projects.Figure(widgetsRepo, domain.MemoryTest))
	s.Equal(32, s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
}

func (s *ResourceTestSuite) TestAStartupWithoutPeriodicSamplesNeverStoresAnAppOnlyStartupPeak() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 20 << 20}
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))

	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTestStartup))
	s.Equal(measuredTest, s.projects.Figure(widgetsRepo, domain.MemoryTest))
	s.Equal(32, s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
}

func (s *ResourceTestSuite) TestMissingOrGoneOwnedProcessesCannotReleaseTheStartupReservation() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.Require().Error(s.watch.TestReady(s.Ctx, slot))
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1640 << 20, Load1: 1, CPUs: 4}
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 64 << 20, 999: 4 * gib}
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code, "a failed ready measurement needs a new readiness confirmation")
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.device.pids[testCheckoutDir] = nil

	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Equal(128, s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
}

func (s *ResourceTestSuite) TestAReplacementSlotRejectsStaleReadinessAndRuntimeAttribution() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 64 << 20}
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.tests.slot.At = slot.At.Add(time.Minute)
	s.Clock.Advance(time.Minute)
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1640 << 20, Load1: 1, CPUs: 4}

	s.Require().Error(s.watch.TestReady(s.Ctx, slot))
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
	s.Equal(slot.At.Add(time.Minute), s.tests.slot.At)
}

func (s *ResourceTestSuite) TestExpiredReadinessCannotChangeTheOriginalDeadline() {
	slot := s.ownerTest()
	s.Clock.Advance(time.Hour)
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 20 << 20}

	s.Require().Error(s.watch.TestReady(s.Ctx, slot))
	s.Zero(s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
	s.Equal(slot.At, s.tests.slot.At)
}

func (s *ResourceTestSuite) TestTestAndQAScopesNeverCountTheSameProcessTwice() {
	slot := s.ownerTest()
	s.device.pids[testCheckoutDir] = []int{701, 701}
	s.device.pids["/runs/ACM-1"] = []int{101, 101, 701}
	s.device.memory = map[int]uint64{101: 96 << 20, 701: 64 << 20}
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.tick(calmDevice)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "review", s.Clock.Now()))
	s.tick(calmDevice)

	s.Equal(96, s.projects.Figure(widgetsRepo, domain.MemoryQA))
	s.Equal(64, s.projects.Figure(widgetsRepo, domain.MemoryTestRuntime))
}

func (s *ResourceTestSuite) TestScopedStartupMeasurementSupersedesOnlyTheStartupFallback() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTest, measuredTest)
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 160 << 20}
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.tick(calmDevice)
	s.device.memory[701] = 20 << 20
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1500 << 20, Load1: 1, CPUs: 4}

	required, err := s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.LessOrEqual(required, s.device.sample.MemAvailable)
	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code, "new QA waits for confirmed runtime")
	s.Equal(160, s.projects.Figure(widgetsRepo, domain.MemoryTestStartup))
	s.Equal(measuredTest, s.projects.Figure(widgetsRepo, domain.MemoryTest))
}

func (s *ResourceTestSuite) TestABusyDeviceKeepsTheOldestRunInsteadOfANewerQAPhase() {
	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	s.tick(busyDevice)
	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: domain.PauseStep, newRunKey: domain.PauseStep}, s.pauses())
	s.Empty(s.device.stopped)
	s.Empty(s.device.killed)
}

func (s *ResourceTestSuite) TestABusyDevicePausesTheLowerProjectFirst() {
	s.setProduct(oldRunKey, "gadgets")

	s.tick(busyDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: domain.PauseParked, newRunKey: domain.PauseParked}, s.pauses(), "project completion now parks every idle lower-project execution")
	s.setProduct(newRunKey, "gadgets")
	s.tick(busyDevice)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey], "a peer in the selected project tier may share capacity")
	s.tick(busyDevice)
	s.Equal(domain.PauseParked, s.pauses()[midRunKey])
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
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 512)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(midRunKey).Code)
	s.device.sample = midDevice
	s.tests.set(true)
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.Equal(domain.PauseTest, s.pauses()[oldRunKey])
	s.tests.set(false)

	s.tick(calmDevice)
	s.Equal(domain.PauseTest, s.pauses()[oldRunKey])
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.tick(calmDevice)

	s.Equal(map[domain.IssueKey]domain.Pause{oldRunKey: "", midRunKey: domain.PauseTest, newRunKey: ""}, s.pauses())
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run", "ACM-1: autopilot resumed ACM-1: continue the run"}, s.waker.lines)
	s.Equal([]string{"sess-ACM-3", "sess-ACM-2", "sess-ACM-1"}, s.closer.closed)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Equal(socket.CodePaused, s.enterQA(midRunKey).Code)
}

func (s *ResourceTestSuite) TestNativeOwnerReleaseUsesTheGlobalQueueBeforeAwardingQAGrants() {
	const higher, lower, last = domain.IssueKey("ACM-900"), domain.IssueKey("ACM-10"), domain.IssueKey("ACM-11")
	combo := 0
	for h, harness := range []string{"claude", "opencode"} {
		for _, order := range []string{"project", "issue", "tracker age"} {
			for _, measured := range []bool{true, false} {
				for _, roomy := range []bool{false, true} {
					for _, wait := range []domain.Pause{domain.PauseLane, domain.PauseParked} {
						combo++
						if combo%2 != h {
							continue
						}
						s.Run(fmt.Sprintf("%s_%s_measured=%t_roomy=%t_%s", harness, order, measured, roomy, wait), func() {
							child := new(ResourceTestSuite)
							child.SetT(s.T())
							child.SetupTest()
							defer child.TearDownTest()
							child.schedulingRuns([]domain.Run{
								{IssueKey: lower, Phase: "qa", IssueCreatedAt: StartTime.AddDate(0, -1, 0)},
								{IssueKey: last, Phase: "qa", IssueCreatedAt: StartTime.AddDate(0, -1, 1)},
							})
							if measured {
								child.projects.set(widgetsRepo, domain.MemoryQA, 2432)
								child.projects.set(gadgetsRepo, domain.MemoryQA, 2432)
							}
							child.device.sample = midDevice
							child.tests.set(true)
							child.Require().NoError(child.watch.ForTest(child.Ctx))
							for _, key := range []domain.IssueKey{lower, last} {
								run, err := child.runs.FindByKey(child.Ctx, key)
								child.Require().NoError(err)
								child.Require().Equal(domain.PauseTest, run.Pause)
							}
							child.Clock.Advance(10 * time.Minute)
							date, product, priority := StartTime.AddDate(0, -1, 2), "widgets", domain.PriorityNone
							switch order {
							case "project":
								product = "gadgets"
								child.Require().NoError(child.runs.SetPriority(child.Ctx, lower, domain.PriorityUrgent, child.Clock.Now()))
							case "issue": priority = domain.PriorityHigh
							case "tracker age": date = StartTime.AddDate(0, -2, 0)
							}
							_, err := child.runs.Create(child.Ctx, domain.Run{IssueKey: higher, Product: product, Phase: "qa", IssueCreatedAt: date}, child.Clock.Now())
							child.Require().NoError(err)
							child.Require().NoError(child.runs.SetPriority(child.Ctx, higher, priority, child.Clock.Now()))
							child.Clock.Advance(time.Minute)
							child.Require().NoError(child.runs.SetSession(child.Ctx, higher, "same-session-restarted", "/runs/ACM-900", child.Clock.Now()))
							child.Require().NoError(child.runs.SetAgentSession(child.Ctx, higher, "original-coordinator", child.Clock.Now()))
							child.Require().NoError(child.runs.SetPause(child.Ctx, higher, wait, nil, child.Clock.Now()))
							child.Require().NoError(child.runs.SetPauseHit(child.Ctx, higher, child.Clock.Now()))
							before, err := child.runs.FindByKey(child.Ctx, higher)
							child.Require().NoError(err)
							first, err := child.runs.FindByKey(child.Ctx, lower)
							child.Require().NoError(err)
							child.True(before.CreatedAt.After(first.CreatedAt))
							if order == "tracker age" { child.True(before.IssueCreatedAt.Before(first.IssueCreatedAt)) }
							proofs := map[domain.IssueKey][]domain.RunRepo{}
							for _, key := range []domain.IssueKey{higher, lower, last} {
								repo := widgetsRepo
								if key == higher && order == "project" { repo = gadgetsRepo }
								child.Require().NoError(child.runs.SetRedBase(child.Ctx, key, domain.RedBase{Repo: repo, BaseSHA: "original-base", TestsSHA: "original-tests",
									TestIDs: []string{"original.test"}, QAFiles: []string{"qa/original_test.go"}, ReProofs: []string{"original re-proof history"}}, child.Clock.Now()))
								proofs[key], err = child.runs.Repos(child.Ctx, key)
								child.Require().NoError(err)
							}
							var highJobs, lowJobs atomic.Int32
							control := child.qaCLI(func(ctx context.Context, req socket.Request) socket.Response {
								if !domain.QAStepActive(ctx, domain.IssueKey(req.Key)) { return socket.Response{Code: socket.CodeError, Error: "execution lacks native admission"} }
								if req.Key == string(higher) { highJobs.Add(1) } else { lowJobs.Add(1) }
								return socket.Response{Output: "admitted execution boundary"}
							})
							defer control.TearDownTest()
							env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}
							call := func(key domain.IssueKey) (int, string) {
								repo := widgetsRepo
								if key == higher && order == "project" { repo = gadgetsRepo }
								code, _, errOut := control.cliRun(env, control.workspace, "gate", string(key), "--repo", repo, "--sha", "original-head")
								return code, errOut
							}
							for _, key := range []domain.IssueKey{higher, lower, last} {
								code, errOut := call(key)
								child.Require().Equal(cli.ExitPaused, code, errOut)
							}
							child.Zero(highJobs.Load())
							child.Zero(lowJobs.Load())
							closed := append([]string(nil), child.closer.closed...)
							killed := append([]int(nil), child.device.killed...)
							child.tests.set(false)
							sample := domain.Resources{MemTotal: 10000 << 20, MemAvailable: 4848 << 20, Load1: 1, CPUs: 4}
							if roomy { sample.MemAvailable = 8752 << 20 }
							if !measured {
								sample.MemAvailable = 2736 << 20
								if roomy { sample.MemAvailable = 4528 << 20 }
							}

							child.tick(sample)

							want := []string{fmt.Sprintf("%s: autopilot resumed %s: continue the run", higher, higher)}
							if roomy && order != "project" {
								for _, key := range []domain.IssueKey{lower, last} { want = append(want, fmt.Sprintf("%s: autopilot resumed %s: continue the run", key, key)) }
							}
							child.Equal(want, child.waker.lines, "owner release must share the existing global queue")
							if roomy { child.device.sample = midDevice }
							code, errOut := call(higher)
							child.Require().Equal(cli.ExitOK, code, errOut)
							child.Equal(int32(1), highJobs.Load())
							child.device.sample = sample
							for range 3 { child.tick(sample) }
							child.Equal(want, child.waker.lines, "no serial lower-run restoration churn")
							for _, key := range []domain.IssueKey{lower, last} {
								code, errOut = call(key)
								if roomy && order != "project" { child.Equal(cli.ExitOK, code, errOut) } else { child.Equal(cli.ExitPaused, code, errOut) }
							}
							if roomy && order != "project" { child.Equal(int32(2), lowJobs.Load()) } else { child.Zero(lowJobs.Load()) }
							child.Equal(closed, child.closer.closed)
							child.Equal(killed, child.device.killed)
							child.Empty(child.device.stopped)
							for _, key := range []domain.IssueKey{higher, lower, last} {
								after, err := child.runs.Repos(child.Ctx, key)
								child.Require().NoError(err)
								child.Equal(proofs[key], after)
							}
							after, err := child.runs.FindByKey(child.Ctx, higher)
							child.Require().NoError(err)
							child.Equal(before.SessionID, after.SessionID)
							child.Equal(before.AgentSession, after.AgentSession)
							child.Equal(before.WorktreeBase, after.WorktreeBase)
							child.Equal(before.IssueCreatedAt, after.IssueCreatedAt)
							child.Empty(child.steps.Running())
						})
					}
				}
			}
		}
	}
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
	s.Equal(domain.PauseParked, s.pauses()[midRunKey], "idle lower projects now wait for completion, not spare memory")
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

// fails when a woken QA run leaves phase qa via status without calling Enter and its stale grant still blocks another waiting QA run.
func (s *ResourceTestSuite) TestLeavingQAWithoutStartingAStepReleasesTheLaneGrant() {
	for _, phase := range []string{"review", "implementing", "pr", "blocked"} {
		s.Run(phase, func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
			for _, key := range []domain.IssueKey{oldRunKey, newRunKey} {
				child.Require().NoError(child.runs.SetPhase(child.Ctx, key, "qa", child.Clock.Now()))
				child.Require().NoError(child.runs.SetPause(child.Ctx, key, domain.PauseParked, nil, child.Clock.Now()))
				child.Require().NoError(child.runs.SetPauseHit(child.Ctx, key, child.Clock.Now()))
			}
			child.tick(calmDevice)
			child.Require().Equal(domain.PauseNone, child.pauses()[oldRunKey])
			child.Require().Equal(domain.PauseParked, child.pauses()[newRunKey])
			child.Require().NoError(child.newStatus(child.guard, 3).Move(child.Ctx, oldRunKey, phase))

			child.tick(calmDevice)

			child.Equal(domain.PauseNone, child.pauses()[newRunKey])
			child.Equal([]string{
				"ACM-1: autopilot resumed ACM-1: continue the run",
				"ACM-3: autopilot resumed ACM-3: continue the run",
			}, child.waker.lines)
			child.Equal(socket.CodeOK, child.enterQA(newRunKey).Code)
		})
	}
}

func (s *ResourceTestSuite) TestARunningQAStepIsNotCountedTwiceAgainstTheFreeMemory() {
	// the gate's 1 GiB is already out of the available memory; what is left covers one more step, not two
	tight := domain.Resources{MemTotal: 10 * gib, MemAvailable: 3*gib + 400<<20, Load1: 1, CPUs: 4}
	s.device.memory = map[int]uint64{101: 512 << 20, 102: 512 << 20}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	defer func() { s.steps.Stop(oldRunKey); <-gate }()
	s.device.sample = tight
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "qa", s.Clock.Now()))

	s.Equal(socket.CodeOK, s.enterQA(newRunKey).Code, "the free memory covers the step")
}

func (s *ResourceTestSuite) TestAHighestProjectWaitsForMemoryThenPreemptsLowerPriority() {
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: gib + 300<<20, Load1: 1, CPUs: 4}
	s.setProduct(newRunKey, "gadgets")
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "qa", s.Clock.Now()))

	s.Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.tick(s.device.sample)
	s.tick(s.device.sample)
	s.Equal(domain.PauseParked, s.pauses()[oldRunKey])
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

type readyBridgePriority struct {
	*usecase.ResourceWatch
	mu sync.Mutex
	ready []domain.TestSlot
}

func (p *readyBridgePriority) TestReady(ctx context.Context, slot domain.TestSlot) error {
	p.mu.Lock()
	p.ready = append(p.ready, slot)
	p.mu.Unlock()
	return p.ResourceWatch.TestReady(ctx, slot)
}

func (p *readyBridgePriority) readySlots() []domain.TestSlot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]domain.TestSlot(nil), p.ready...)
}

type readyBridgeShell struct {
	next usecase.ITestShell
	start string
	entered chan struct{}
	release chan struct{}
	once sync.Once
	onStart func()
}

func (s *readyBridgeShell) RunIn(ctx context.Context, dir, logPath, command string) error {
	if command == s.start {
		if s.onStart != nil {
			s.onStart()
		}
		close(s.entered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.release:
		}
	}
	return s.next.RunIn(ctx, dir, logPath, command)
}

func (s *readyBridgeShell) unblock() {
	s.once.Do(func() { close(s.release) })
}

type readyBridgeFixture struct {
	priority *readyBridgePriority
	waker *fakeWaker
	steps *socket.Steps
	guard *usecase.Ask
	projects *fakeProjects
	device *fakeDevice
	slots *testslot.Store
	clock *expiryClock
	shell *readyBridgeShell
	data usecase.PRTestData
}

func (s *PRTestTestSuite) readinessBridge(registry config.Registry) *readyBridgeFixture {
	clock := &expiryClock{now: s.Clock.Now()}
	device := &fakeDevice{
		sample: domain.Resources{MemTotal: 10 * gib, MemAvailable: 1640 << 20, Load1: 1, CPUs: 4},
		pids: map[string][]int{s.checkout(): {701}}, memory: map[int]uint64{701: 64 << 20},
	}
	projects := &fakeProjects{
		projects: map[string]config.ProjectLoad{"widgets": {Repos: []string{prRepo}}},
		figures: map[string]map[domain.MemoryKind]int{prRepo: {domain.MemoryQA: lightQA, domain.MemoryTest: measuredTest}},
	}
	slots := testslot.New(s.slots)
	waker, steps, guard := &fakeWaker{}, socket.NewSteps(), s.newAsk()
	priority := &readyBridgePriority{ResourceWatch: usecase.NewResourceWatch(usecase.ResourceWatchData{
		Limits: testLimits, ResumeTicks: 2, Projects: projects, Sampler: device, Processes: device,
		Runs: s.runs, Waker: waker, Tests: slots, Steps: steps, Sessions: &fakeCloser{},
		Guard: guard, Now: clock.Now,
	})}
	d := s.testerData("acme", registry)
	shell := &readyBridgeShell{next: d.Shell, start: registry.Projects[0].Repos[0].Test.Start,
		entered: make(chan struct{}), release: make(chan struct{})}
	d.Shell, d.Priority, d.Slots, d.Now = shell, priority, slots, clock.Now
	return &readyBridgeFixture{priority: priority, waker: waker, steps: steps, guard: guard, projects: projects, device: device, slots: slots,
		clock: clock, shell: shell, data: d}
}

func (s *PRTestTestSuite) bridgeAdmission(f *readyBridgeFixture, allowed bool) {
	unlock, err := f.priority.Enter(s.Ctx, statusRunKey)
	if allowed {
		s.Require().NoError(err)
		unlock()
		return
	}
	s.Require().ErrorIs(err, usecase.ErrLaneBusy)
}

func (s *PRTestTestSuite) TestResourceBridge_OwnerStopResumesHigherLaneWaiterBeforeHeldQA() {
	const higher = domain.IssueKey("ACM-900")
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			f := child.readinessBridge(registry)
			f.projects.set(prRepo, domain.MemoryQA, 2432)
			child.Require().NoError(child.runs.SetPhase(child.Ctx, statusRunKey, "qa", child.Clock.Now()))
			f.shell.unblock()
			tester := usecase.NewPRTest(f.data)
			defer tester.Wait()
			child.Require().True(child.testMain(tester, registry))
			tester.Wait()
			slot, held, err := f.slots.Current()
			child.Require().NoError(err)
			child.Require().True(held)
			run, err := child.runs.FindByKey(child.Ctx, statusRunKey)
			child.Require().NoError(err)
			child.Require().Equal(domain.PauseTest, run.Pause)
			_, err = child.runs.Create(child.Ctx, domain.Run{IssueKey: higher, Product: "widgets", Phase: "qa", IssueCreatedAt: StartTime.AddDate(0, -1, 0)}, f.clock.Now())
			child.Require().NoError(err)
			child.Require().NoError(child.runs.SetPriority(child.Ctx, higher, domain.PriorityHigh, f.clock.Now()))
			child.Require().NoError(child.runs.SetSession(child.Ctx, higher, "original-higher-session", child.T().TempDir(), f.clock.Now()))
			var highJobs, lowJobs atomic.Int32
			control := new(CLISuite)
			control.SetT(child.T())
			control.SetupTest()
			defer control.TearDownTest()
			mux := socket.NewMux()
			mux.Register(socket.VerbGate, socket.QALane(f.priority, f.steps, child.runs, f.guard, f.clock.Now,
				func(ctx context.Context, req socket.Request) socket.Response {
					if !domain.QAStepActive(ctx, domain.IssueKey(req.Key)) { return socket.Response{Code: socket.CodeError, Error: "execution lacks native admission"} }
					if req.Key == string(higher) { highJobs.Add(1) } else { lowJobs.Add(1) }
					return socket.Response{Output: "admitted execution boundary"}
				}))
			control.start(mux)
			call := func(key domain.IssueKey) (int, string) {
				code, _, errOut := control.cliRun(map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}, control.workspace,
					"gate", string(key), "--repo", prRepo, "--sha", "original-head")
				return code, errOut
			}
			code, errOut := call(higher)
			child.Require().Equal(cli.ExitPaused, code, errOut)

			stopped, err := tester.StopMain(child.Ctx, statusChannelID, mainThreadTS, prRepo)
			child.Require().NoError(err)
			child.Require().True(stopped)
			child.FileExists(filepath.Join(child.workspace, "stops.log"))
			_, held, err = f.slots.Current()
			child.Require().NoError(err)
			child.Require().False(held)
			child.Equal(slot.At.Add(time.Hour), slot.ExpiresAt())
			f.device.sample = domain.Resources{MemTotal: 10000 << 20, MemAvailable: 4848 << 20, Load1: 1, CPUs: 4}
			child.Require().NoError(f.priority.Tick(child.Ctx))

			child.Equal([]string{"ACM-900: autopilot resumed ACM-900: continue the run"}, f.waker.lines)
			code, errOut = call(higher)
			child.Equal(cli.ExitOK, code, errOut)
			code, errOut = call(statusRunKey)
			child.Equal(cli.ExitPaused, code, errOut)
			child.Equal(int32(1), highJobs.Load())
			child.Zero(lowJobs.Load())
			child.Empty(f.steps.Running())
		})
	}
}

func (s *PRTestTestSuite) TestResourceBridge_FreshPRAndDefaultReadinessReleaseTheBuildReservation() {
	for _, kind := range []string{"PR", "default"} {
		s.Run(kind, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			f := child.readinessBridge(registry)
			tester := usecase.NewPRTest(f.data)
			defer tester.Wait()
			defer f.shell.unblock()
			var executions atomic.Int32
			control := new(CLISuite)
			control.SetT(child.T())
			control.SetupTest()
			defer control.TearDownTest()
			mux := socket.NewMux()
			mux.Register(socket.VerbGate, socket.QALane(f.priority, f.steps, child.runs, f.guard, f.clock.Now,
				func(context.Context, socket.Request) socket.Response { executions.Add(1); return socket.Response{} }))
			control.start(mux)
			args := []string{"gate", string(statusRunKey), "--repo", prRepo, "--sha", "head"}
			if kind == "PR" {
				child.click(tester)
			} else {
				child.Require().True(child.testMain(tester, registry))
			}
			select {
			case <-f.shell.entered:
			case <-time.After(5 * time.Second):
				child.FailNow("native test did not reach its start command")
			}
			original, held, err := f.slots.Current()
			child.Require().NoError(err)
			child.Require().True(held)
			child.bridgeAdmission(f, false)
			parked, err := child.runs.FindByKey(child.Ctx, statusRunKey)
			child.Require().NoError(err)
			child.Require().Equal(domain.PauseTest, parked.Pause)
			code, _, errOut := control.viaEnv(args...)
			child.Equal(cli.ExitPaused, code, errOut)
			child.Zero(executions.Load())
			child.Empty(f.waker.lines)
			child.Empty(f.priority.readySlots())
			child.Zero(f.projects.Figure(prRepo, domain.MemoryTestRuntime))
			f.clock.Advance(5 * time.Minute)
			f.device.mu.Lock()
			f.device.memory[701] = 20 << 20
			f.device.mu.Unlock()
			f.shell.unblock()
			tester.Wait()

			running, held, err := tester.Running()
			child.Require().NoError(err)
			child.Require().True(held)
			child.Equal(usecase.TestReady, running.State.Phase)
			child.Equal(original.At, running.Slot.At)
			child.Equal(original.At.Add(time.Hour), running.Slot.ExpiresAt())
			calls := f.priority.readySlots()
			child.Require().Len(calls, 1)
			child.Equal(original.At, calls[0].At)
			child.Equal(64, f.projects.Figure(prRepo, domain.MemoryTestStartup))
			child.Equal(32, f.projects.Figure(prRepo, domain.MemoryTestRuntime))
			child.Equal(measuredTest, f.projects.Figure(prRepo, domain.MemoryTest))
			code, _, errOut = control.viaEnv(args...)
			child.Equal(cli.ExitPaused, code, errOut)
			child.Zero(executions.Load())
			child.Require().NoError(f.priority.Tick(child.Ctx))
			restored, err := child.runs.FindByKey(child.Ctx, statusRunKey)
			child.Require().NoError(err)
			child.Equal(domain.PauseNone, restored.Pause)
			child.False(restored.PauseHit)
			child.Equal(parked.Phase, restored.Phase)
			child.Equal(parked.AgentSession, restored.AgentSession)
			child.Equal(parked.WorktreeBase, restored.WorktreeBase)
			child.Equal([]string{"ACM-9: autopilot resumed ACM-9: continue the run"}, f.waker.lines)
			code, _, errOut = control.viaEnv(args...)
			child.Equal(cli.ExitOK, code, errOut)
			child.Equal(int32(1), executions.Load())
			child.bridgeAdmission(f, true)
			current, stillHeld, err := f.slots.Current()
			child.Require().NoError(err)
			child.True(stillHeld)
			child.Equal(original.At, current.At)
			child.Equal(original.ExpiresAt(), current.ExpiresAt())
			child.Equal(original.AttemptID, current.AttemptID)
			child.Require().NoError(f.priority.Tick(child.Ctx))
			child.Equal([]string{"ACM-9: autopilot resumed ACM-9: continue the run"}, f.waker.lines)
		})
	}
}

func (s *PRTestTestSuite) TestResourceBridge_RestoredPRAndDefaultReadinessKeepTheOriginalDeadline() {
	for _, kind := range []string{"PR", "default"} {
		s.Run(kind, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			f := child.readinessBridge(registry)
			original := domain.TestSlot{Workspace: "acme", Repo: prRepo, Dir: child.checkout(),
				Stop: registry.Projects[0].Repos[0].Test.Stop, At: f.clock.Now().Add(-20 * time.Minute)}
			if kind == "PR" {
				original.IssueKey = statusRunKey
			} else {
				original.ThreadTS, original.CardChannel = mainThreadTS, statusChannelID
			}
			_, held, err := f.slots.Claim(original)
			child.Require().NoError(err)
			child.Require().True(held)
			child.bridgeAdmission(f, false)
			f.clock.Advance(5 * time.Minute)
			f.device.memory[701] = 20 << 20
			tester := usecase.NewPRTest(f.data)
			tester.Resume(child.Ctx, child.channels(registry))
			tester.Wait()

			running, held, err := tester.Running()
			child.Require().NoError(err)
			child.Require().True(held)
			child.Equal(usecase.TestReady, running.State.Phase)
			child.Equal(original.At, running.Slot.At)
			child.Equal(original.At.Add(time.Hour), running.Slot.ExpiresAt())
			calls := f.priority.readySlots()
			child.Require().Len(calls, 1)
			child.Equal(original.At, calls[0].At)
			child.Zero(f.projects.Figure(prRepo, domain.MemoryTestStartup), "restoring an app proves no build peak")
			child.Equal(32, f.projects.Figure(prRepo, domain.MemoryTestRuntime))
			child.Equal(measuredTest, f.projects.Figure(prRepo, domain.MemoryTest))
			child.bridgeAdmission(f, true)
		})
	}
}

func (s *PRTestTestSuite) TestResourceBridge_FailedStartsAndFailedProbesNeverConfirmRuntime() {
	for _, kind := range []string{"PR", "default"} {
		for _, failure := range []string{"start", "probe"} {
			s.Run(fmt.Sprintf("%s/%s", kind, failure), func() {
				child := new(PRTestTestSuite)
				child.SetT(s.T())
				child.SetupTest()
				defer child.TearDownTest()
				appTest := child.appTest()
				if failure == "start" {
					appTest.Start = "exit 1"
				} else {
					app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(http.StatusServiceUnavailable)
					}))
					defer app.Close()
					appTest.URL = app.URL
				}
				registry := child.registry(appTest)
				f := child.readinessBridge(registry)
				f.data.Sleep = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
				tester := usecase.NewPRTest(f.data)
				defer tester.Wait()
				defer f.shell.unblock()
				if kind == "PR" {
					child.click(tester)
				} else {
					child.Require().True(child.testMain(tester, registry))
				}
				select {
				case <-f.shell.entered:
				case <-time.After(5 * time.Second):
					child.FailNow("native test did not reach its start command")
				}
				child.bridgeAdmission(f, false)
				f.shell.unblock()
				tester.Wait()

				child.Empty(f.priority.readySlots())
				child.Zero(f.projects.Figure(prRepo, domain.MemoryTestRuntime))
				child.Zero(f.projects.Figure(prRepo, domain.MemoryTestStartup))
				_, held, err := f.slots.Current()
				child.Require().NoError(err)
				child.False(held)
				child.FileExists(filepath.Join(child.workspace, "stops.log"))
			})
		}
	}
}

func (s *PRTestTestSuite) TestResourceBridge_MeasurementFailureKeepsTheAppReadyAndTheReservationConservative() {
	for _, kind := range []string{"PR", "default"} {
		s.Run(kind, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			f := child.readinessBridge(registry)
			tester := usecase.NewPRTest(f.data)
			defer tester.Wait()
			defer f.shell.unblock()
			if kind == "PR" {
				child.click(tester)
			} else {
				child.Require().True(child.testMain(tester, registry))
			}
			select {
			case <-f.shell.entered:
			case <-time.After(5 * time.Second):
				child.FailNow("native test did not reach its start command")
			}
			original, held, err := f.slots.Current()
			child.Require().NoError(err)
			child.Require().True(held)
			child.bridgeAdmission(f, false)
			f.device.mu.Lock()
			f.device.memoryErr = errors.New("PSS unavailable")
			f.device.mu.Unlock()
			f.shell.unblock()
			tester.Wait()

			running, held, err := tester.Running()
			child.Require().NoError(err)
			child.Require().True(held)
			child.Equal(usecase.TestReady, running.State.Phase)
			child.Equal(original.At, running.Slot.At)
			child.Equal(original.At.Add(time.Hour), running.Slot.ExpiresAt())
			child.Require().Len(f.priority.readySlots(), 1)
			child.Zero(f.projects.Figure(prRepo, domain.MemoryTestRuntime))
			child.Zero(f.projects.Figure(prRepo, domain.MemoryTestStartup))
			child.Equal(measuredTest, f.projects.Figure(prRepo, domain.MemoryTest))
			child.bridgeAdmission(f, false)
			child.NoFileExists(filepath.Join(child.workspace, "stops.log"))
		})
	}
}

func (s *PRTestTestSuite) TestResourceBridge_CalibratedStartupCanStartBelowTheLegacyFloor() {
	for _, tc := range []struct { kind string; available uint64 }{
		{kind: "PR", available: 2232 << 20}, {kind: "default", available: 2232 << 20},
		{kind: "PR", available: 2561 << 20}, {kind: "default", available: 2561 << 20},
	} {
		s.Run(fmt.Sprintf("%s/%d", tc.kind, tc.available>>20), func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			f := child.readinessBridge(registry)
			f.projects.set(prRepo, domain.MemoryTestStartup, 544)
			f.projects.set(prRepo, domain.MemoryTestRuntime, 128)
			f.projects.set(prRepo, domain.MemoryTest, 2688)
			f.device.sample.MemAvailable = tc.available
			f.device.pids[child.checkout()] = nil
			f.data.FreeMemory = func() (uint64, error) { return tc.available, nil }
			var polls atomic.Int32
			f.data.Sleep = func(context.Context, time.Duration) error {
				polls.Add(1)
				return context.DeadlineExceeded
			}
			f.shell.onStart = func() {
				f.device.mu.Lock()
				defer f.device.mu.Unlock()
				f.device.pids[child.checkout()] = []int{701}
				f.device.memory[701] = 20 << 20
			}
			f.shell.unblock()
			tester := usecase.NewPRTest(f.data)
			if tc.kind == "PR" {
				child.click(tester)
			} else {
				child.Require().True(child.testMain(tester, registry))
			}
			tester.Wait()

			child.Zero(polls.Load(), "a calibrated startup with policy headroom must not wait for 3 GiB")
			running, held, err := tester.Running()
			child.Require().NoError(err)
			child.Require().True(held)
			child.Equal(usecase.TestReady, running.State.Phase)
			child.Equal(f.clock.Now(), running.Slot.At)
			child.Equal(f.clock.Now().Add(time.Hour), running.Slot.ExpiresAt())
			child.FileExists(filepath.Join(child.checkout(), "started"))
			child.Equal(544, f.projects.Figure(prRepo, domain.MemoryTestStartup))
			child.Equal(128, f.projects.Figure(prRepo, domain.MemoryTestRuntime))
			child.Equal(2688, f.projects.Figure(prRepo, domain.MemoryTest))
		})
	}
}

func (s *PRTestTestSuite) TestResourceBridge_StartupGuardRefusesInsufficientAndUnknownBudgets() {
	for _, tc := range []struct {
		name string
		startup int
		available uint64
	}{
		{name: "reserve does not fit", startup: 544, available: 1600 << 20},
		{name: "startup does not fit", startup: 2000, available: 2232 << 20},
		{name: "startup is missing", available: 2232 << 20},
		{name: "startup is invalid", startup: -1, available: 2232 << 20},
	} {
		s.Run(tc.name, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			f := child.readinessBridge(registry)
			f.projects.set(prRepo, domain.MemoryTestStartup, tc.startup)
			f.projects.set(prRepo, domain.MemoryTestRuntime, 128)
			f.device.sample.MemAvailable = tc.available
			f.device.pids[child.checkout()] = nil
			f.data.FreeMemory = func() (uint64, error) { return tc.available, nil }
			var polls atomic.Int32
			f.data.Sleep = func(context.Context, time.Duration) error {
				polls.Add(1)
				return context.DeadlineExceeded
			}
			f.shell.unblock()
			tester := usecase.NewPRTest(f.data)
			child.click(tester)
			tester.Wait()

			child.Equal(int32(1), polls.Load())
			state, ok := tester.State(statusRunKey, prRepo)
			child.Require().True(ok)
			child.Equal(usecase.TestFailed, state.Phase)
			child.Empty(f.priority.readySlots())
			child.NoFileExists(filepath.Join(child.checkout(), "started"))
			child.Equal(tc.startup, f.projects.Figure(prRepo, domain.MemoryTestStartup))
			child.Equal(128, f.projects.Figure(prRepo, domain.MemoryTestRuntime))
		})
	}
}

func (s *ResourceTestSuite) TestStartupRequirementCountsSafetyAndQAResidentCreditsOnce() {
	s.projects.set(widgetsRepo, domain.MemoryQA, 1000)
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.device.memory = map[int]uint64{101: 600 << 20, 102: 200 << 20, 701: 64 << 20}
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	slot := s.ownerTest()
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.sample = domain.Resources{MemTotal: 10000 << 20, MemAvailable: 2232 << 20, Load1: 1, CPUs: 4}
	s.Require().NoError(s.watch.ForTest(s.Ctx))

	required, err := s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.Equal(uint64(1880<<20), required, "1200 reserve + 200 unspent QA + 480 unspent startup")
	s.Equal(domain.PauseNone, s.pauses()[oldRunKey])
	s.device.memory[101] = 100 << 20
	required, err = s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.Equal(uint64(2380<<20), required, "the next poll must refresh QA resident credits")
	s.device.memoryErr = errors.New("PSS unavailable")
	required, err = s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.Equal(uint64(2744<<20), required, "unreadable residents cannot reduce any reservation")
}

func (s *ResourceTestSuite) TestForTestSuccessAloneDoesNotProveStartupMemoryFits() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.device.sample = domain.Resources{MemTotal: 10000 << 20, MemAvailable: 1500 << 20, Load1: 1, CPUs: 4}
	s.Require().NoError(s.watch.ForTest(s.Ctx))

	required, err := s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.Equal(uint64(1744<<20), required)
	s.Greater(required, s.device.sample.MemAvailable)
	s.Clock.Advance(time.Hour)
	_, err = s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().Error(err)
	s.Equal(slot.At, s.tests.slot.At)
}

func (s *ResourceTestSuite) TestUnknownStartupRetainsTheLegacyFloorAndLargerCommitments() {
	slot := s.ownerTest()
	s.device.sample = domain.Resources{MemTotal: 10000 << 20, MemAvailable: 8000 << 20, Load1: 1, CPUs: 4}
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.projects.set(widgetsRepo, domain.MemoryTest, 500)
	s.Require().NoError(s.watch.ForTest(s.Ctx))

	required, err := s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.Equal(uint64(3072<<20), required)
	s.projects.set(widgetsRepo, domain.MemoryTest, 2688)
	required, err = s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.Equal(uint64(3888<<20), required)
}

func (s *PRTestTestSuite) TestResourceBridge_ResourceFailureGoesToTheControlRoomNotTheOwner() {
	registry := s.registry(s.appTest())
	f := s.readinessBridge(registry)
	f.data.FreeMemory = func() (uint64, error) { return 1024 << 20, nil }
	var polls atomic.Int32
	f.data.Sleep = func(context.Context, time.Duration) error {
		if polls.Add(1) > 24 { return context.DeadlineExceeded }
		return nil
	}
	queue := usecase.NewControlQueue(usecase.ControlQueueData{
		Sessions: new(queuedRoom), Projects: priorities{"widgets": domain.ProjectNormal}, Now: f.clock.Now,
	})
	f.data.Control = queue
	f.shell.unblock()
	tester := usecase.NewPRTest(f.data)
	s.Require().True(s.testMain(tester, registry))
	tester.Wait()

	for _, post := range s.slack.Posts() {
		s.NotContains(post.Text, "stop the other stack")
	}
	ctx, cancel := context.WithTimeout(s.Ctx, time.Second)
	defer cancel()
	line, err := queue.Take(ctx)
	s.Require().NoError(err)
	s.Contains(line, "test startup fault")
	s.Contains(line, prRepo)
	s.Contains(line, "default branch")
	s.Contains(line, mainThreadTS)
	s.Contains(line, "1024 MiB")
	s.NotContains(line, string(statusRunKey))
}

func (s *PRTestTestSuite) TestResourceBridge_CallerOriginalStartCannotStartAnAttempt() {
	appTest, _ := s.markedApp()
	registry := s.registry(appTest)
	f := s.readinessBridge(registry)
	f.device.sample.MemAvailable = 1024 << 20
	var available atomic.Uint64
	available.Store(1024 << 20)
	f.data.FreeMemory = func() (uint64, error) { return available.Load(), nil }
	f.data.Sleep = func(context.Context, time.Duration) error { return nil }
	f.shell.unblock()
	requests := repository.NewIntakeRequest(s.DB)
	_, err := requests.ClaimTest(s.Ctx, statusChannelID, mainThreadTS, prRepo, f.clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(requests.SetState(s.Ctx, statusChannelID, mainThreadTS, domain.IntakeTesting, f.clock.Now()))
	original := f.clock.Now()
	first := usecase.NewPRTest(f.data)
	s.Require().True(s.testMain(first, registry))
	first.Wait()
	_, held, err := f.slots.Current()
	s.Require().NoError(err)
	s.Require().False(held)
	f.clock.Advance(10 * time.Minute)
	available.Store(2232 << 20)
	f.device.sample.MemAvailable = 2232 << 20
	f.device.pids[s.checkout()] = nil
	f.projects.set(prRepo, domain.MemoryTestStartup, 544)
	f.projects.set(prRepo, domain.MemoryTestRuntime, 128)
	f.shell.onStart = func() {
		f.device.mu.Lock()
		defer f.device.mu.Unlock()
		f.device.pids[s.checkout()] = []int{701}
		f.device.memory[701] = 20 << 20
	}
	retry := usecase.MainTest{ChannelID: statusChannelID, ThreadTS: mainThreadTS, Repo: registry.Projects[0].Repos[0], OriginalStart: original.Add(time.Minute)}
	started, err := first.TestMain(s.Ctx, retry)
	s.Require().Error(err, "a retry cannot move the observed failed test's start")
	s.False(started)
	retry.OriginalStart = original
	started, err = first.TestMain(s.Ctx, retry)
	s.Require().Error(err, "even an exact caller timestamp is not retry authority")
	s.False(started)
	first.Wait()
	_, held, err = first.Running()
	s.Require().NoError(err)
	s.False(held)
	s.NoFileExists(filepath.Join(s.workspace, "app-up"))
	authorized, err := requests.Find(s.Ctx, statusChannelID, mainThreadTS)
	s.Require().NoError(err)
	s.Equal(domain.IntakeTesting, authorized.State)
	s.Empty(authorized.Issue.Key)
	stopped, err := first.StopCurrent(s.Ctx)
	s.Require().NoError(err)
	s.Require().True(stopped)
	started, err = first.TestMain(s.Ctx, retry)
	s.Require().Error(err, "a known user stop revokes the observed failure proof")
	s.False(started)
}

func (s *PRTestTestSuite) TestResourceBridge_UnboundRetryTransportFailsClosed() {
	for _, callerTime := range []bool{false, true} {
		s.Run(fmt.Sprintf("caller time %t", callerTime), func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			appTest, _ := child.markedApp()
			registry := child.registry(appTest)
			f := child.readinessBridge(registry)
			f.shell.unblock()
			requests := repository.NewIntakeRequest(child.DB)
			_, err := requests.ClaimTest(child.Ctx, statusChannelID, mainThreadTS, prRepo, f.clock.Now())
			child.Require().NoError(err)
			child.Require().NoError(requests.SetState(child.Ctx, statusChannelID, mainThreadTS, domain.IntakeTesting, f.clock.Now()))
			tester := usecase.NewPRTest(f.data)
			intake := usecase.NewIntake(usecase.IntakeData{
				Registry: registry, ChannelProducts: child.channels(registry), Requests: requests,
				Runs: child.runs, Tests: tester, Now: f.clock.Now,
			})
			req := socket.Request{ThreadTS: mainThreadTS, Repo: prRepo}
			if callerTime { req.Text = f.clock.Now().Format(time.RFC3339Nano) }
			resp := socket.NewRequestTestRetryHandler(intake)(child.Ctx, req)

			child.Equal(socket.CodeError, resp.Code)
			if callerTime {
				child.Contains(resp.Error, "caller-supplied")
			} else {
				child.Contains(resp.Error, "trusted original owner-test attempt")
			}
			tester.Wait()
			select {
			case <-f.shell.entered:
				child.Fail("an unauthorized retry ran the start command")
			default:
			}
			child.NoFileExists(filepath.Join(child.workspace, "stops.log"))
			_, held, err := f.slots.Current()
			child.Require().NoError(err)
			child.False(held)
		})
	}
}

func (s *CLISuite) TestResourceBridge_RetryCLIRejectsTimeFlagsAndRequiresControlRoom() {
	rec := new(recorder)
	mux := socket.NewMux()
	mux.Register(socket.VerbRequestTestRetry, rec.Handle)
	s.start(mux)
	for _, args := range [][]string{
		{"request-test-retry", mainThreadTS},
		{"request-test-retry", mainThreadTS, prRepo, "--original-start", "bad"},
		{"request-test-retry", mainThreadTS, prRepo, "--original-start", "2026-01-01T00:00:00Z", "--original-start", "2026-01-01T00:01:00Z"},
	} {
		code, _, _ := s.viaEnv(args...)
		s.NotZero(code)
	}
	s.Empty(rec.reqs)
	args := []string{"request-test-retry", mainThreadTS, prRepo}
	code, _, errOut := s.cliRun(map[string]string{"AUTOPILOT_SOCKET": s.sockPath}, "/workspace/.autopilot-runs/task/repo", args...)
	s.NotZero(code)
	s.Contains(errOut, "control room")
	s.Empty(rec.reqs)
	code, _, errOut = s.viaEnv(args...)
	s.Equal(0, code, errOut)
	s.Equal(socket.Request{Verb: socket.VerbRequestTestRetry, ThreadTS: mainThreadTS, Repo: prRepo}, rec.last())
}

func (s *CLISuite) TestResourceBridge_RetryCannotAcceptCallerStartOverride() {
	rec := new(recorder)
	mux := socket.NewMux()
	mux.Register(socket.VerbRequestTestRetry, rec.Handle)
	s.start(mux)

	code, _, _ := s.viaEnv("request-test-retry", mainThreadTS, prRepo, "--original-start", "2026-01-01T00:00:00Z")
	s.NotZero(code, "the caller cannot override the trusted original attempt time")
	s.Empty(rec.reqs)
}

func (s *ResourceTestSuite) TestOwnerPriorityParksLocalExecutionInPlanningAndPreservesFiles() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1410 << 20, CPUs: 4}
	s.device.memory = map[int]uint64{301: 400 << 20, 302: 100 << 20}
	s.device.releaseOnKill = true
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	base := s.T().TempDir()
	s.Require().NoError(s.runs.SetSession(s.Ctx, newRunKey, "planning-session", base, s.Clock.Now()))
	s.device.pids[base] = []int{301, 302, 399}
	s.device.tools[base] = []int{399}
	receipt := filepath.Join(base, "receipt.json")
	s.Require().NoError(os.WriteFile(receipt, []byte(`{"saved":true}`), 0o600))

	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.Equal(domain.PauseTest, s.pauses()[newRunKey])
	s.Contains(s.closer.closed, "planning-session")
	s.ElementsMatch([]int{301, 302, 399}, s.device.killed)
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("planning"), run.Phase)
	s.Equal(base, run.WorktreeBase)
	s.True(run.EndedAt.IsZero())
	data, err := os.ReadFile(receipt)
	s.Require().NoError(err)
	s.Equal(`{"saved":true}`, string(data))
	required, err := s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.LessOrEqual(required, s.device.sample.MemAvailable)
}

func (s *ResourceTestSuite) TestOwnerPriorityOverridesHighestProjectStartupBypass() {
	s.setProduct(oldRunKey, "gadgets")
	s.projects.set(gadgetsRepo, domain.MemoryQA, lightQA)
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.ownerTest()
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1410 << 20, CPUs: 4}

	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestOwnerPriorityOverridesAnEarlierQAGrant() {
	s.Require().NoError(s.runs.SetPause(s.Ctx, oldRunKey, domain.PauseLane, nil, s.Clock.Now()))
	s.tick(calmDevice)
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.ownerTest()
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1410 << 20, CPUs: 4}

	s.Equal(socket.CodePaused, s.enterQA(oldRunKey).Code)
}

func (s *ResourceTestSuite) TestOwnerPriorityResumesPlanningOnlyBesideConfirmedRuntimeThatFits() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryQA, 1000)
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "planning", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPause(s.Ctx, newRunKey, domain.PauseTest, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, newRunKey, s.Clock.Now()))
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.tick(calmDevice)
	s.Equal(domain.PauseTest, s.pauses()[newRunKey], "startup is not confirmed runtime")
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 20 << 20}
	s.Require().NoError(s.watch.TestReady(s.Ctx, slot))
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: 2000 << 20, CPUs: 4})
	s.Equal(domain.PauseTest, s.pauses()[newRunKey])
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: 2350 << 20, CPUs: 4})

	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
	s.Contains(s.waker.lines, "ACM-3: autopilot resumed ACM-3: continue the run")
}

func (s *ResourceTestSuite) TestOwnerPriorityLeavesInactiveSessionsToTheirNormalTrigger() {
	s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, newRunKey, "pr", s.Clock.Now()))
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 1410 << 20, CPUs: 4}
	s.device.memory = map[int]uint64{301: 400 << 20, 302: 100 << 20}
	s.device.releaseOnKill = true
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	s.Equal(domain.PauseTest, s.pauses()[newRunKey])
	s.tests.held = false
	s.tick(calmDevice)

	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("pr"), run.Phase)
	s.Equal(domain.PauseNone, run.Pause)
	s.NotContains(s.waker.lines, "ACM-3: autopilot resumed ACM-3: continue the run")
	s.True(run.EndedAt.IsZero())
}

func (s *PRTestTestSuite) TestResourceBridge_OwnerWaitsForControlRecoveryWithoutResettingDeadline() {
	registry := s.registry(s.appTest())
	f := s.readinessBridge(registry)
	f.projects.set(prRepo, domain.MemoryTestStartup, 544)
	f.projects.set(prRepo, domain.MemoryTestRuntime, 128)
	f.device.sample.MemAvailable = 1410 << 20
	f.device.pids[s.checkout()] = nil
	queue := usecase.NewControlQueue(usecase.ControlQueueData{
		Sessions: new(queuedRoom), Projects: priorities{"widgets": domain.ProjectNormal}, Now: f.clock.Now,
	})
	f.data.Control = queue
	f.data.FreeMemory = func() (uint64, error) {
		sample, err := f.device.Sample(s.Ctx)
		return sample.MemAvailable, err
	}
	var polls atomic.Int32
	f.data.Sleep = func(context.Context, time.Duration) error {
		if polls.Add(1) == 25 {
			f.device.mu.Lock()
			f.device.sample.MemAvailable = 2232 << 20
			f.device.mu.Unlock()
			f.clock.Advance(10 * time.Minute)
		}
		return nil
	}
	f.shell.onStart = func() {
		f.device.mu.Lock()
		defer f.device.mu.Unlock()
		f.device.pids[s.checkout()] = []int{701}
		f.device.memory[701] = 20 << 20
	}
	f.shell.unblock()
	original := f.clock.Now()
	tester := usecase.NewPRTest(f.data)
	s.Require().True(s.testMain(tester, registry))
	tester.Wait()

	running, held, err := tester.Running()
	s.Require().NoError(err)
	s.Require().True(held)
	s.Equal(usecase.TestReady, running.State.Phase)
	s.Equal(original, running.Slot.At)
	s.Equal(original.Add(time.Hour), running.Slot.ExpiresAt())
	s.Equal(int32(25), polls.Load())
	ctx, cancel := context.WithTimeout(s.Ctx, time.Second)
	defer cancel()
	line, err := queue.Take(ctx)
	s.Require().NoError(err)
	s.Contains(line, "test startup fault")
	s.Contains(line, "1410 MiB")
	s.FileExists(filepath.Join(s.checkout(), "started"))
}

func (s *PRTestTestSuite) TestResourceBridge_UserStoppedTestCannotBeRetriedAfterRestart() {
	appTest, _ := s.markedApp()
	registry := s.registry(appTest)
	f := s.readinessBridge(registry)
	f.shell.unblock()
	requests := repository.NewIntakeRequest(s.DB)
	_, err := requests.ClaimTest(s.Ctx, statusChannelID, mainThreadTS, prRepo, f.clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(requests.SetState(s.Ctx, statusChannelID, mainThreadTS, domain.IntakeTesting, f.clock.Now()))
	first := usecase.NewPRTest(f.data)
	s.Require().True(s.testMain(first, registry))
	first.Wait()
	original, held, err := f.slots.Current()
	s.Require().NoError(err)
	s.Require().True(held)
	stopped, err := first.StopCurrent(s.Ctx)
	s.Require().NoError(err)
	s.Require().True(stopped)
	attempt, found, err := testslot.New(s.slots).Attempt(original)
	s.Require().NoError(err)
	s.Require().True(found)
	s.Equal(domain.TestAttemptUserStopped, attempt.State)
	d := f.data
	restartedShell := &readyBridgeShell{next: f.shell.next, start: appTest.Start, entered: make(chan struct{}), release: make(chan struct{})}
	restartedShell.unblock()
	d.Shell = restartedShell
	restored := usecase.NewPRTest(d)
	intake := usecase.NewIntake(usecase.IntakeData{
		Registry: registry, ChannelProducts: s.channels(registry), Requests: requests, Runs: s.runs, Tests: restored, Now: f.clock.Now,
	})

	err = intake.RetryFailedTest(s.Ctx, mainThreadTS, prRepo)
	restored.Wait()
	s.Require().Error(err, "a testing intake row is not durable proof of a failed startup")
	_, held, err = f.slots.Current()
	s.Require().NoError(err)
	s.False(held)
	s.NoFileExists(filepath.Join(s.workspace, "app-up"))
}

func (s *PRTestTestSuite) TestResourceBridge_OwnerStartupPreemptsOwnedDevelopmentForBothHarnesses() {
	for _, tc := range []struct {
		harness string
		phase domain.Phase
		conversation string
	}{
		{harness: "claude", phase: "planning", conversation: "saved-conversation"},
		{harness: "opencode", phase: "implementing"},
	} {
		s.Run(tc.harness, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			f := child.readinessBridge(registry)
			f.projects.set(prRepo, domain.MemoryTestStartup, 544)
			f.projects.set(prRepo, domain.MemoryTestRuntime, 128)
			f.device.sample.MemAvailable = 1410 << 20
			f.device.pids[child.checkout()] = nil
			f.device.pids[child.base] = []int{811}
			f.device.tools = map[string][]int{child.base: {811}}
			f.device.memory[811] = 600 << 20
			f.device.memory[999] = 1000 << 20
			f.device.releaseOnKill = true
			child.Require().NoError(child.runs.SetPhase(child.Ctx, statusRunKey, tc.phase, f.clock.Now()))
			child.Require().NoError(child.runs.SetAgentSession(child.Ctx, statusRunKey, tc.conversation, f.clock.Now()))
			f.data.FreeMemory = func() (uint64, error) {
				sample, err := f.device.Sample(child.Ctx)
				return sample.MemAvailable, err
			}
			f.data.Sleep = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
			f.shell.onStart = func() {
				f.device.mu.Lock()
				defer f.device.mu.Unlock()
				f.device.pids[child.checkout()] = []int{701}
				f.device.memory[701] = 20 << 20
			}
			f.shell.unblock()
			tester := usecase.NewPRTest(f.data)
			original := f.clock.Now()
			child.Require().True(child.testMain(tester, registry))
			tester.Wait()

			running, held, err := tester.Running()
			child.Require().NoError(err)
			child.Require().True(held)
			child.Equal(usecase.TestReady, running.State.Phase)
			child.Equal(original.Add(time.Hour), running.Slot.ExpiresAt())
			child.Equal([]int{811}, f.device.killed)
			child.Equal(uint64(1000<<20), f.device.memory[999])
			run, err := child.runs.FindByKey(child.Ctx, statusRunKey)
			child.Require().NoError(err)
			child.Equal(tc.phase, run.Phase)
			child.Equal(tc.conversation, run.AgentSession)
			child.Equal(child.base, run.WorktreeBase)
			child.True(run.EndedAt.IsZero())
			child.FileExists(filepath.Join(child.checkout(), "started"))
		})
	}
}

func (s *ResourceTestSuite) TestOwnerPriorityCanPreemptARunningGateOfTheHighestProject() {
	s.setProduct(oldRunKey, "gadgets")
	s.projects.set(gadgetsRepo, domain.MemoryQA, heavyQA)
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	gate := s.runningGate(oldRunKey)
	s.device.sample = domain.Resources{MemTotal: 10 * gib, MemAvailable: 2 * gib, CPUs: 4}
	s.ownerTest()

	s.Require().NoError(s.watch.ForTest(s.Ctx))
	resp := <-gate
	s.Equal(socket.CodePaused, resp.Code)
	s.Equal(domain.PauseTest, s.pauses()[oldRunKey])
	s.Contains(s.closer.closed, "sess-ACM-1")
	run, err := s.runs.FindByKey(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("qa"), run.Phase)
	s.True(run.EndedAt.IsZero())
}

func (s *PRTestTestSuite) TestResourceBridge_QueuedRecoveryCannotExtendTheOriginalHour() {
	registry := s.registry(s.appTest())
	f := s.readinessBridge(registry)
	f.projects.set(prRepo, domain.MemoryTestStartup, 544)
	f.device.sample.MemAvailable = 1410 << 20
	f.device.pids[s.checkout()] = nil
	f.data.FreeMemory = func() (uint64, error) { return 1410 << 20, nil }
	f.data.Control = usecase.NewControlQueue(usecase.ControlQueueData{
		Sessions: new(queuedRoom), Projects: priorities{"widgets": domain.ProjectNormal}, Now: f.clock.Now,
	})
	var polls atomic.Int32
	f.data.Sleep = func(context.Context, time.Duration) error {
		if polls.Add(1) == 25 { f.clock.Advance(time.Hour) }
		return nil
	}
	f.shell.unblock()
	tester := usecase.NewPRTest(f.data)
	original := f.clock.Now()
	s.Require().True(s.testMain(tester, registry))
	tester.Wait()

	_, held, err := f.slots.Current()
	s.Require().NoError(err)
	s.False(held)
	s.Equal(original.Add(time.Hour), f.clock.Now())
	s.Equal(int32(25), polls.Load())
	s.NoFileExists(filepath.Join(s.checkout(), "started"))
}

func (s *ResourceTestSuite) TestStartupRequirementRetainsObservedPeakButDropsGoneResidentCredits() {
	slot := s.ownerTest()
	s.projects.set(widgetsRepo, domain.MemoryTestStartup, 544)
	s.projects.set(widgetsRepo, domain.MemoryTestRuntime, 128)
	s.device.sample = domain.Resources{MemTotal: 10000 << 20, MemAvailable: 6000 << 20, CPUs: 4}
	s.device.pids[testCheckoutDir] = []int{701}
	s.device.memory = map[int]uint64{701: 640 << 20}
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	required, err := s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.Equal(uint64(1200<<20), required)
	s.device.pids[testCheckoutDir] = nil

	required, err = s.watch.TestStartMemory(s.Ctx, slot)
	s.Require().NoError(err)
	s.Equal(uint64(1840<<20), required)
	s.Equal(544, s.projects.Figure(widgetsRepo, domain.MemoryTestStartup))
}

func (s *PRTestTestSuite) TestDurableOwnerRetry_OriginalThreadAfterFailedStartupAndDaemonReopen() {
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			app, _ := child.markedApp()
			broken := app
			broken.Start = "exit 1"
			registry := child.registry(broken)
			conversation := ""
			if harness == "claude" { conversation = "saved-conversation" }
			child.Require().NoError(child.runs.SetAgentSession(child.Ctx, statusRunKey, conversation, child.Clock.Now()))
			f := child.readinessBridge(registry)
			f.shell.unblock()
			requests := repository.NewIntakeRequest(child.DB)
			_, err := requests.ClaimTest(child.Ctx, statusChannelID, mainThreadTS, prRepo, f.clock.Now())
			child.Require().NoError(err)
			child.Require().NoError(requests.SetState(child.Ctx, statusChannelID, mainThreadTS, domain.IntakeTesting, f.clock.Now()))
			original := f.clock.Now()
			first := usecase.NewPRTest(f.data)
			child.Require().True(child.testMain(first, registry))
			first.Wait()
			_, held, err := f.slots.Current()
			child.Require().NoError(err)
			child.Require().False(held)
			f.clock.Advance(10 * time.Minute)
			registry = child.registry(app)
			d := f.data
			d.Registry = registry
			d.Slots = testslot.New(child.slots)
			var starts atomic.Int32
			fixed := &readyBridgeShell{next: f.shell.next, start: app.Start, entered: make(chan struct{}), release: make(chan struct{}), onStart: func() { starts.Add(1) }}
			fixed.unblock()
			d.Shell = fixed
			restored := usecase.NewPRTest(d)
			intake := usecase.NewIntake(usecase.IntakeData{
				Registry: registry, ChannelProducts: child.channels(registry), Requests: requests,
				Runs: child.runs, Tests: restored, Now: f.clock.Now,
			})
			control := new(CLISuite)
			control.SetT(child.T())
			control.SetupTest()
			defer control.TearDownTest()
			mux := socket.NewMux()
			mux.Register(socket.VerbRequestTestRetry, socket.NewRequestTestRetryHandler(intake))
			control.start(mux)

			code, _, errOut := control.viaEnv("request-test-retry", mainThreadTS, prRepo)
			child.Require().Equal(0, code, errOut)
			restored.Wait()
			running, held, err := restored.Running()
			child.Require().NoError(err)
			child.Require().True(held)
			child.Equal(usecase.TestReady, running.State.Phase)
			child.Equal(mainThreadTS, running.Slot.ThreadTS)
			child.Equal(statusChannelID, running.Slot.CardChannel)
			child.Equal(original, running.Slot.At)
			child.Equal(original.Add(time.Hour), running.Slot.ExpiresAt())
			child.FileExists(filepath.Join(child.workspace, "app-up"))
			code, _, errOut = control.viaEnv("request-test-retry", mainThreadTS, prRepo)
			child.Equal(0, code, errOut)
			restored.Wait()
			child.Equal(int32(1), starts.Load(), "duplicate retry reuses the same attempt")
			run, err := child.runs.FindByKey(child.Ctx, statusRunKey)
			child.Require().NoError(err)
			child.Equal(conversation, run.AgentSession)
		})
	}
}

type durableRetryFixture struct {
	bridge *readyBridgeFixture
	registry config.Registry
	requests *repository.IntakeRequest
	original domain.TestSlot
	tester *usecase.PRTest
	intake *usecase.Intake
	fixed *readyBridgeShell
}

func (s *PRTestTestSuite) failedOwnerRetry() *durableRetryFixture {
	app, _ := s.markedApp()
	broken := app
	broken.Start = "exit 1"
	registry := s.registry(broken)
	f := s.readinessBridge(registry)
	f.shell.unblock()
	requests := repository.NewIntakeRequest(s.DB)
	_, err := requests.ClaimTest(s.Ctx, statusChannelID, mainThreadTS, prRepo, f.clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(requests.SetState(s.Ctx, statusChannelID, mainThreadTS, domain.IntakeTesting, f.clock.Now()))
	first := usecase.NewPRTest(f.data)
	s.Require().True(s.testMain(first, registry))
	first.Wait()
	a, found, err := f.slots.Attempt(domain.TestSlot{Workspace: "acme", CardChannel: statusChannelID, ThreadTS: mainThreadTS, Repo: prRepo})
	s.Require().NoError(err)
	s.Require().True(found)
	s.Require().Equal(domain.TestAttemptFailed, a.State)
	registry = s.registry(app)
	d := f.data
	d.Registry, d.Slots = registry, testslot.New(s.slots)
	fixed := &readyBridgeShell{next: f.shell.next, start: app.Start, entered: make(chan struct{}), release: make(chan struct{})}
	fixed.unblock()
	d.Shell = fixed
	tester := usecase.NewPRTest(d)
	intake := usecase.NewIntake(usecase.IntakeData{Registry: registry, ChannelProducts: s.channels(registry), Requests: requests, Runs: s.runs, Tests: tester, Now: f.clock.Now})
	return &durableRetryFixture{bridge: f, registry: registry, requests: requests, original: a.Slot, tester: tester, intake: intake, fixed: fixed}
}

func (s *PRTestTestSuite) TestDurableOwnerRetry_RejectsStoppedExpiredForgedAndConflictingRequests() {
	for _, reason := range []string{"user stopped", "expired", "wrong timestamp", "wrong workspace", "wrong channel", "ambiguous channel", "wrong repo", "work run", "conflicting test", "answered", "fix authorized"} {
		s.Run(reason, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			f := child.failedOwnerRetry()
			ts, repo := mainThreadTS, prRepo
			var occupied domain.TestSlot
			switch reason {
			case "user stopped":
				stopped, err := f.tester.StopMain(child.Ctx, statusChannelID, mainThreadTS, prRepo)
				child.Require().NoError(err)
				child.Require().True(stopped)
			case "expired":
				f.bridge.clock.Advance(time.Hour)
			case "wrong timestamp":
				ts = "1700002000.000999"
			case "wrong workspace":
				d := f.bridge.data
				d.Registry, d.Workspace, d.Shell, d.Slots = f.registry, "other", f.fixed, testslot.New(child.slots)
				f.tester = usecase.NewPRTest(d)
				f.intake = usecase.NewIntake(usecase.IntakeData{Registry: f.registry, ChannelProducts: child.channels(f.registry), Requests: f.requests, Runs: child.runs, Tests: f.tester, Now: f.bridge.clock.Now})
			case "wrong channel":
				_, err := f.requests.ClaimTest(child.Ctx, "C2", mainThreadTS, prRepo, f.bridge.clock.Now())
				child.Require().NoError(err)
				child.Require().NoError(f.requests.SetState(child.Ctx, "C2", mainThreadTS, domain.IntakeTesting, f.bridge.clock.Now()))
				f.intake = usecase.NewIntake(usecase.IntakeData{Registry: f.registry, ChannelProducts: map[string]config.Project{"C2": f.registry.Projects[0]}, Requests: f.requests, Runs: child.runs, Tests: f.tester, Now: f.bridge.clock.Now})
			case "ambiguous channel":
				_, err := f.requests.ClaimTest(child.Ctx, "C2", mainThreadTS, prRepo, f.bridge.clock.Now())
				child.Require().NoError(err)
				child.Require().NoError(f.requests.SetState(child.Ctx, "C2", mainThreadTS, domain.IntakeTesting, f.bridge.clock.Now()))
				channels := child.channels(f.registry)
				channels["C2"] = f.registry.Projects[0]
				f.intake = usecase.NewIntake(usecase.IntakeData{Registry: f.registry, ChannelProducts: channels, Requests: f.requests, Runs: child.runs, Tests: f.tester, Now: f.bridge.clock.Now})
			case "wrong repo":
				repo = "other-app"
			case "work run":
				_, err := child.runs.Create(child.Ctx, domain.Run{IssueKey: "ACM-44", Product: "widgets", ChannelID: statusChannelID, RequestTS: mainThreadTS, ThreadTS: mainThreadTS, Phase: "implementing"}, f.bridge.clock.Now())
				child.Require().NoError(err)
			case "conflicting test":
				occupied = domain.TestSlot{Workspace: "acme", Repo: "other-app", ThreadTS: "1700002000.000999", At: f.bridge.clock.Now()}
				_, claimed, err := f.bridge.slots.Claim(occupied)
				child.Require().NoError(err)
				child.Require().True(claimed)
			case "answered":
				child.Require().NoError(f.requests.SetState(child.Ctx, statusChannelID, mainThreadTS, domain.IntakeAnswered, f.bridge.clock.Now()))
			case "fix authorized":
				auth, err := f.requests.Find(child.Ctx, statusChannelID, mainThreadTS)
				child.Require().NoError(err)
				auth.FixRequested = domain.FixExplicit
				child.Require().NoError(f.requests.SetFixRequested(child.Ctx, auth, f.bridge.clock.Now()))
			}

			resp := socket.NewRequestTestRetryHandler(f.intake)(child.Ctx, socket.Request{ThreadTS: ts, Repo: repo})
			child.Equal(socket.CodeError, resp.Code)
			f.tester.Wait()
			child.NoFileExists(filepath.Join(child.workspace, "app-up"))
			current, held, err := testslot.New(child.slots).Current()
			child.Require().NoError(err)
			child.Equal(reason == "conflicting test", held)
			if held { child.Equal(occupied, current) }
			a, found, err := testslot.New(child.slots).Attempt(f.original)
			child.Require().NoError(err)
			child.Require().True(found)
			child.Equal(f.original.At, a.Slot.At)
		})
	}
}

func (s *PRTestTestSuite) TestDurableOwnerRetry_ReadyStopAndNewExplicitMessageKeepSeparateAttempts() {
	f := s.failedOwnerRetry()
	s.Require().NoError(f.intake.RetryFailedTest(s.Ctx, mainThreadTS, prRepo))
	f.tester.Wait()
	a, _, err := testslot.New(s.slots).Attempt(f.original)
	s.Require().NoError(err)
	s.Equal(domain.TestAttemptReady, a.State)
	stopped, err := f.tester.StopCurrent(s.Ctx)
	s.Require().NoError(err)
	s.Require().True(stopped)
	a, _, err = testslot.New(s.slots).Attempt(f.original)
	s.Require().NoError(err)
	s.Equal(domain.TestAttemptUserStopped, a.State)
	s.Require().Error(f.intake.RetryFailedTest(s.Ctx, mainThreadTS, prRepo))
	f.bridge.clock.Advance(time.Minute)
	d := f.bridge.data
	d.Registry, d.Slots = f.registry, testslot.New(s.slots)
	shell := &readyBridgeShell{next: f.fixed.next, start: f.fixed.start, entered: make(chan struct{}), release: make(chan struct{})}
	shell.unblock()
	d.Shell = shell
	fresh := usecase.NewPRTest(d)
	newTS := "1700002000.000200"
	started, err := fresh.TestMain(s.Ctx, usecase.MainTest{ChannelID: statusChannelID, ThreadTS: newTS, Repo: f.registry.Projects[0].Repos[0]})
	s.Require().NoError(err)
	s.Require().True(started)
	fresh.Wait()
	running, held, err := fresh.Running()
	s.Require().NoError(err)
	s.Require().True(held)
	s.Equal(newTS, running.Slot.ThreadTS)
	s.Equal(f.bridge.clock.Now(), running.Slot.At)
	s.NotEqual(f.original.AttemptID, running.Slot.AttemptID)
	a, _, err = testslot.New(s.slots).Attempt(f.original)
	s.Require().NoError(err)
	s.Equal(domain.TestAttemptUserStopped, a.State)
}

func (s *PRTestTestSuite) TestDurableOwnerRetry_StopFailureKeepsSlotAndCannotRestartOnResume() {
	f := s.failedOwnerRetry()
	registry := f.registry
	registry.Projects[0].Repos[0].Test.Stop = "exit 1"
	d := f.bridge.data
	d.Registry, d.Slots, d.Shell = registry, testslot.New(s.slots), f.fixed
	var starts atomic.Int32
	f.fixed.onStart = func() { starts.Add(1) }
	tester := usecase.NewPRTest(d)
	intake := usecase.NewIntake(usecase.IntakeData{Registry: registry, ChannelProducts: s.channels(registry), Requests: f.requests, Runs: s.runs, Tests: tester, Now: f.bridge.clock.Now})
	s.Require().NoError(intake.RetryFailedTest(s.Ctx, mainThreadTS, prRepo))
	tester.Wait()
	_, err := tester.StopCurrent(s.Ctx)
	s.Require().Error(err)
	current, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.Require().True(held)
	s.Equal(f.original.AttemptID, current.AttemptID)
	s.Equal(f.original.At, current.At)
	a, _, err := testslot.New(s.slots).Attempt(f.original)
	s.Require().NoError(err)
	s.Equal(domain.TestAttemptUserStopped, a.State)
	d.Slots = testslot.New(s.slots)
	reopened := usecase.NewPRTest(d)
	reopened.Resume(s.Ctx, s.channels(registry))
	reopened.Wait()
	s.Equal(int32(1), starts.Load(), "terminal stop intent survives daemon restart even while cleanup fails")
	_, held, err = testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	s.Require().Error(intake.RetryFailedTest(s.Ctx, mainThreadTS, prRepo))
}

func (s *PRTestTestSuite) TestDurableOwnerRetry_ExpiryPersistsBeforeSlotReleaseAndRejectsAfterReopen() {
	f := s.failedOwnerRetry()
	s.Require().NoError(f.intake.RetryFailedTest(s.Ctx, mainThreadTS, prRepo))
	f.tester.Wait()
	f.bridge.clock.Advance(time.Hour)
	_, err := f.tester.CheckExpiry(s.Ctx)
	s.Require().NoError(err)
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.False(held)
	a, found, err := testslot.New(s.slots).Attempt(f.original)
	s.Require().NoError(err)
	s.Require().True(found)
	s.Equal(domain.TestAttemptExpired, a.State)
	s.Equal(f.original.At, a.Slot.At)
	s.NoFileExists(filepath.Join(s.workspace, "app-up"))
	s.Require().Error(f.intake.RetryFailedTest(s.Ctx, mainThreadTS, prRepo))
}

// fails when a run parked for an owner's test keeps the pause "test" after that test ended while a higher unfinished
// project holds it: its pause must name the project barrier, and the run resumes once that project completes.
func (s *ResourceTestSuite) TestAnEndedTestHandsItsParkedRunsToTheProjectBarrier() {
	for _, phase := range []domain.Phase{"qa", "implementing"} {
		s.Run(string(phase), func() {
			child := new(ResourceTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			child.setProduct(newRunKey, "gadgets")
			child.setPhase(newRunKey, "pr")
			child.setPhase(oldRunKey, string(phase))
			child.Require().NoError(child.runs.SetPause(child.Ctx, oldRunKey, domain.PauseTest, nil, child.Clock.Now()))
			child.Require().NoError(child.runs.SetPauseHit(child.Ctx, oldRunKey, child.Clock.Now()))
			child.tests.set(false)

			child.tick(calmDevice)
			child.Equal(domain.PauseParked, child.pauses()[oldRunKey], "no owner's test runs: the barrier holds the run")
			child.NotContains(child.waker.lines, "ACM-1: autopilot resumed ACM-1: continue the run")

			child.Require().NoError(child.runs.End(child.Ctx, newRunKey, child.Clock.Now()))
			child.tick(calmDevice)
			child.Equal(domain.PauseNone, child.pauses()[oldRunKey])
			child.Contains(child.waker.lines, "ACM-1: autopilot resumed ACM-1: continue the run")
		})
	}
}

func (s *ResourceTestSuite) TestALaneWakeThatCannotReachTheSessionKeepsTheWaitForTheNextTick() {
	s.projects.set(widgetsRepo, domain.MemoryQA, heavyQA)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	s.Require().Equal(socket.CodePaused, s.enterQA(newRunKey).Code)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, oldRunKey, "review", s.Clock.Now()))
	s.waker.err = errors.New("cannot write the inbox: no space left on device")

	s.device.sample = calmDevice
	s.Error(s.watch.Tick(s.Ctx))

	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseLane, run.Pause, "a lost wake must not leave an idle session that holds the QA lane")
	s.True(run.PauseHit)
	s.waker.err = nil
	s.tick(calmDevice)
	s.Equal([]string{"ACM-3: autopilot resumed ACM-3: continue the run"}, s.waker.lines)
	s.Equal(domain.PauseNone, s.pauses()[newRunKey])
}

// fails when the restarted session of a run that the lane resumed beside an owner's test gets the stored exit 76 of
// the gate the test stopped, while its row has no pause, so no resume line ever comes (TECH-262)
func (s *ResourceTestSuite) TestAGateStoppedByAnOwnersTestIsDecidedAgainAfterTheLaneResumesItsRun() {
	s.projects.set(widgetsRepo, domain.MemoryQA, 1024)
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	handler, req := s.stepStoppedByOwnersTest(socket.VerbGate, oldRunKey)
	s.confirmOwnerReady()
	s.tick(domain.Resources{MemTotal: 10 * gib, MemAvailable: 2400 << 20, Load1: 1, CPUs: 4})
	s.Require().Contains(s.waker.lines, "ACM-1: autopilot resumed ACM-1: continue the run")
	s.Require().Equal(domain.PauseNone, s.pauses()[oldRunKey])

	resp := handler(s.Ctx, req)

	s.requireDecidedAgain(oldRunKey, resp)
}

func (s *ResourceTestSuite) TestTheEndOfATestLetsTheGateItStoppedRunAgain() {
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	handler, req := s.stepStoppedByOwnersTest(socket.VerbGate, oldRunKey)
	s.tests.set(false)
	s.tick(calmDevice)
	s.tick(calmDevice)
	s.requireEveryRunResumedOrPausedAndMarked()
	s.Require().Contains(s.waker.lines, "ACM-1: autopilot resumed ACM-1: continue the run")

	resp := handler(s.Ctx, req)

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal(ownerStoppedVerdict, resp.Output)
}

func (s *ResourceTestSuite) TestTheEndOfATestLetsTheRedProofItStoppedOutsideQARunAgain() {
	handler, req := s.stepStoppedByOwnersTest(socket.VerbRed, newRunKey)
	s.tests.set(false)
	s.tick(calmDevice)
	s.Require().Contains(s.waker.lines, "ACM-3: autopilot resumed ACM-3: continue the run")

	resp := handler(s.Ctx, req)

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal(ownerStoppedVerdict, resp.Output)
}

func (s *ResourceTestSuite) TestAGateRefusedAgainAfterTheTestEndsRecordsItsOwnPause() {
	s.Require().Equal(socket.CodeOK, s.enterQA(oldRunKey).Code)
	handler, req := s.stepStoppedByOwnersTest(socket.VerbGate, oldRunKey)
	s.tests.set(false)
	s.tick(calmDevice)
	s.tick(calmDevice)
	s.Require().Contains(s.waker.lines, "ACM-1: autopilot resumed ACM-1: continue the run")
	s.device.sample = criticalDevice

	resp := handler(s.Ctx, req)

	s.Equal(socket.CodePaused, resp.Code, resp.Error)
	run, err := s.runs.FindByKey(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseStep, run.Pause)
	s.True(run.PauseHit)
}
