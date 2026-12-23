package usecase

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	testsFolder = ".autopilot-tests"
	// uncalibrated startups retain the legacy free-memory floor.
	minTestMemory = 3 << 30
	// memoryPolls is how many poll intervals a test start waits for the memory that the frozen runs free.
	memoryPolls = 24
)

// ITestPriority gives an owner's test the whole device: it takes the QA lane from every run.
type ITestPriority interface {
	ForTest(ctx context.Context) error
}

// TestPhase is where the test of a PR is.
type TestPhase string

const (
	TestStarting TestPhase = "starting"
	TestReady    TestPhase = "ready"
	TestFailed   TestPhase = "failed"
	// TestBusy means another test holds the device, so this one did not start.
	TestBusy    TestPhase = "busy"
	TestStopped TestPhase = "stopped"
)

// TestState is what the test page shows for the PR of a run's repo.
type TestState struct {
	Phase TestPhase
	// Detail says what the test does now, or why it did not start.
	Detail string
	// URL is the app, once Phase is TestReady.
	URL string
}

// ErrTestStarting refuses a stop while the start of the test still runs.
var ErrTestStarting = errors.New("the test is still starting; stop it when it is up or has failed")

// TestPages builds the address of the test page of a run's repo.
type TestPages struct {
	base     func() string
	registry config.Registry
}

// NewTestPages takes base, the test page address of the settings; an empty base gives no test page.
func NewTestPages(base string, registry config.Registry) TestPages {
	return NewLiveTestPages(func() string { return base }, registry)
}

// NewLiveTestPages reads the test page address at each use, as a tunnel that opens after the start gives it; ""
// gives no test page.
func NewLiveTestPages(base func() string, registry config.Registry) TestPages {
	return TestPages{base: func() string { return strings.TrimRight(base(), "/") }, registry: registry}
}

// URL is the test page of the repo of a run, or "" when the repo has no test.
func (p TestPages) URL(run domain.Run, repo string) string {
	if p.base == nil {
		return ""
	}
	base := p.base()
	if base == "" {
		return ""
	}
	project, ok := p.registry.Project(run.Product)
	if !ok {
		return ""
	}
	if r, ok := project.Repo(repo); !ok || !r.Test.Enabled() {
		return ""
	}
	return fmt.Sprintf("%s/test/%s/%s", base, run.IssueKey, repo)
}

// IAppURLs gives the public address of the test app of a repo, such as its tunnel, once it is open.
type IAppURLs interface {
	Get(repo string) (string, bool)
	// Await waits until the address of repo is known or ctx ends.
	Await(ctx context.Context, repo string)
}

// StaticURLs is a fixed IAppURLs.
type StaticURLs map[string]string

func (u StaticURLs) Get(repo string) (string, bool) {
	url, ok := u[repo]
	return url, ok
}

func (u StaticURLs) Await(context.Context, string) {}

// ITestGit checks out a ref of origin, such as the head of a pull request or the default branch.
type ITestGit interface {
	CheckoutRef(ctx context.Context, repo, dir, ref string) (string, error)
}

// ITestShell runs a registry command in a folder.
type ITestShell interface {
	RunIn(ctx context.Context, dir, logPath, command string) error
}

// ITestSlots holds the one test slot of the device, which every service of the device shares.
type ITestSlots interface {
	Claim(slot domain.TestSlot) (domain.TestSlot, bool, error)
	Current() (domain.TestSlot, bool, error)
	Save(slot domain.TestSlot) error
	Release(workspace string, key domain.IssueKey, repo string) error
}

type ITestAttempts interface {
	Attempt(source domain.TestSlot) (domain.TestAttempt, bool, error)
	SetAttemptState(slot domain.TestSlot, state domain.TestAttemptState) error
	RetryClaim(source domain.TestSlot, now time.Time) (domain.TestSlot, bool, error)
	CancelAttempts(source domain.TestSlot) (bool, error)
}

// ITestSlack posts the lines of a test to a thread, shows a PR test on the PR card and a default branch test on its
// own card, and offers to replace the test that holds the device.
type ITestSlack interface {
	IStatusSlack
	IPRCardSlack
	BusyCard(ctx context.Context, channelID string, c slackpost.BusyCard) error
	TestCard(ctx context.Context, channelID string, c slackpost.TestCard) (string, error)
	UpdateTestCard(ctx context.Context, channelID, ts string, c slackpost.TestCard) error
	CloseTestCard(ctx context.Context, channelID, ts, text, state string) error
}

// ITestRuns is the part of the run store that a test uses.
type ITestRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
}

type PRTestData struct {
	// Channels copies the general run events to the project's other channels; nil means Slack only.
	Channels IBroadcast
	// Workspace is the agterm workspace of this service; the device slot names it.
	Workspace       string
	WorkspaceFolder string
	Registry        config.Registry
	RepoPath        func(repo string) string
	Git             ITestGit
	GH              IPROpenGit
	Reviews         IDocumentReviewStop
	Shell           ITestShell
	// Cleanup runs before each test start to free the disk that old builds hold; empty runs nothing.
	Cleanup         string
	Slots           ITestSlots
	Priority        ITestPriority
	Slack           ITestSlack
	// OwnerID and TestPages redraw the PR card, which shows the running test.
	OwnerID   string
	TestPages TestPages
	Runs      ITestRuns
	HTTP      *http.Client
	// AppURLs maps a repo to the public address of its test app, such as a tunnel; a repo without one shows its
	// test URL.
	AppURLs IAppURLs
	// FreeMemory returns the bytes the system can still give.
	FreeMemory func() (uint64, error)
	// Background is the parent of a test, which outlives the click.
	Background   context.Context
	Timeout      time.Duration
	PollInterval time.Duration
	Sleep        func(ctx context.Context, d time.Duration) error
	Now          func() time.Time
	Control      IControlRoom
	StopTimeout  time.Duration
	Timer        func(time.Duration) (<-chan time.Time, func())
}

type IDocumentReviewStop interface {
	Stop(ctx context.Context, key domain.IssueKey, repo string) error
}

// PRTest starts the PR of a run's repo on the owner's click, so the owner can try it before the merge, and the
// default branch of a repo on the owner's test command. A device runs one test at a time: a start while the slot is
// taken tells who holds it and offers a button that stops that test and starts this one.
type PRTest struct {
	d      PRTestData
	mu     sync.Mutex
	states map[string]TestState
	// cards are the posted cards of the running default branch tests, by test key.
	cards map[string]postedTestCard
	// starts are the tests that still start, by test key.
	starts  map[string]*testStart
	pending sync.WaitGroup
	lifecycle chan struct{}
	commands  chan struct{}
	changed   chan struct{}
	expiryMu  sync.Mutex
	expiry    testExpiry
}

// testStart is the start of one test. closing is set when its task no longer needs it; done closes when it ended.
type testStart struct {
	cancel  context.CancelFunc
	closing bool
	done    chan struct{}
}

type postedTestCard struct {
	channelID string
	ts        string
	card      slackpost.TestCard
}

func NewPRTest(d PRTestData) *PRTest {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.StopTimeout <= 0 || d.StopTimeout > 30*time.Second {
		d.StopTimeout = 30 * time.Second
	}
	if d.Background == nil {
		d.Background = context.Background()
	}
	if d.Timer == nil {
		d.Timer = func(delay time.Duration) (<-chan time.Time, func()) {
			timer := time.NewTimer(delay)
			return timer.C, func() { timer.Stop() }
		}
	}
	return &PRTest{d: d, states: map[string]TestState{}, cards: map[string]postedTestCard{}, starts: map[string]*testStart{},
		lifecycle: make(chan struct{}, 1), commands: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
}

// Wait blocks until the started tests have finished starting.
func (t *PRTest) Wait() {
	t.pending.Wait()
}

// begin runs the start of the test key k in the background; CloseFor can end it early.
func (t *PRTest) begin(k string, slot domain.TestSlot, start func(ctx context.Context)) {
	remaining := slot.ExpiresAt().Sub(t.d.Now())
	if slot.Expired(t.d.Now()) {
		remaining = 0
	}
	if t.d.Timeout > 0 {
		remaining = min(remaining, t.d.Timeout)
	}
	ctx, cancel := context.WithTimeout(t.d.Background, remaining)
	st := &testStart{cancel: cancel, done: make(chan struct{})}
	t.mu.Lock()
	t.starts[k] = st
	t.mu.Unlock()
	t.pending.Go(func() {
		defer close(st.done)
		defer cancel()
		start(ctx)
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.starts[k] == st { delete(t.starts, k) }
	})
	t.testChanged()
}

// ready marks the test key k as up; false means the test is being closed.
func (t *PRTest) ready(k, appURL string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st := t.starts[k]; st != nil && st.closing {
		return false
	}
	t.states[k] = TestState{Phase: TestReady, Detail: "the app answers", URL: appURL}
	return true
}

func (t *PRTest) closing(k string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.starts[k]
	return st != nil && st.closing
}

// CloseFor closes the test of the repo that the device runs for the run: its PR test, or the default branch test of
// its thread. A test that still starts is ended first. It reports false when no such test runs.
func (t *PRTest) CloseFor(ctx context.Context, run domain.Run, repo string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, t.d.StopTimeout)
	defer cancel()
	unlock, err := t.lockTest(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	slot, ok, err := t.d.Slots.Current()
	if err != nil {
		return false, fmt.Errorf("cannot read the test slot: %w", err)
	}
	if !ok {
		if attempts, supported := t.d.Slots.(ITestAttempts); supported {
			canceled, err := attempts.CancelAttempts(domain.TestSlot{Workspace: t.d.Workspace, CardChannel: run.ChannelID, ThreadTS: run.ThreadTS, Repo: repo})
			if err != nil { return false, fmt.Errorf("cannot revoke pending failed-test retries: %w", err) }
			return canceled, nil
		}
		return false, nil
	}
	if !slot.OfThread(t.d.Workspace, run.ThreadTS, repo) && !slot.Of(t.d.Workspace, run.IssueKey, repo) {
		return false, nil
	}
	return t.closeSlot(ctx, slot, run.ChannelID)
}

// closeSlot closes the test of this service that holds the slot; a test that still starts is ended first.
// channelID is where the card of a default branch test is.
func (t *PRTest) closeSlot(ctx context.Context, slot domain.TestSlot, channelID string) (bool, error) {
	k := testKey(slot.IssueKey, slot.Repo)
	if slot.IssueKey == "" {
		k = mainTestKey(slot.ThreadTS, slot.Repo)
	}
	t.mu.Lock()
	st := t.starts[k]
	if st != nil {
		st.closing = true
		st.cancel()
	}
	t.mu.Unlock()
	if st != nil {
		select {
		case <-st.done:
		case <-ctx.Done():
			return false, fmt.Errorf("the start of the test of %s did not end: %w", slot.Label(), ctx.Err())
		}
	}
	stop := func() (bool, error) { return t.stop(ctx, slot.IssueKey, slot.Repo) }
	if slot.IssueKey == "" {
		stop = func() (bool, error) { return t.stopMain(ctx, channelID, slot.ThreadTS, slot.Repo) }
	}
	stopped, err := stop()
	return stopped || (st != nil && err == nil), err
}

// StopCurrent stops the test that holds the device slot, whichever service or thread started it, and frees the
// slot. It reports false when the slot is free.
func (t *PRTest) StopCurrent(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, t.d.StopTimeout)
	defer cancel()
	unlock, err := t.lockTest(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	slot, ok, err := t.d.Slots.Current()
	if err != nil {
		return false, fmt.Errorf("cannot read the test slot: %w", err)
	}
	if !ok {
		if attempts, supported := t.d.Slots.(ITestAttempts); supported {
			canceled, err := attempts.CancelAttempts(domain.TestSlot{Workspace: t.d.Workspace})
			if err != nil { return false, fmt.Errorf("cannot revoke pending failed-test retries: %w", err) }
			return canceled, nil
		}
		return false, nil
	}
	if slot.Workspace == t.d.Workspace {
		t.mu.Lock()
		channelID := t.cards[mainTestKey(slot.ThreadTS, slot.Repo)].channelID
		t.mu.Unlock()
		return t.closeSlot(ctx, slot, channelID)
	}
	// the test of another service: only its checkout and stop command are known here
	stopped, err := t.stopSlot(ctx, slot, domain.TestAttemptUserStopped)
	if err != nil || !stopped {
		return stopped, err
	}
	log.Info().Ctx(ctx).Msgf("stopped the test of %s of workspace %s", slot.Label(), slot.Workspace)
	return true, nil
}

// State is the test state of a run's repo; false when no test was clicked since the service started.
func (t *PRTest) State(key domain.IssueKey, repo string) (TestState, bool) {
	return t.stateOf(testKey(key, repo))
}

// RunningTest is the test of this service that holds the device slot, and how far it got.
type RunningTest struct {
	Slot  domain.TestSlot
	State TestState
}

// Running is the test of this service that holds the device slot; false when the slot is free or a test of another
// service holds it.
func (t *PRTest) Running() (RunningTest, bool, error) {
	slot, ok, err := t.d.Slots.Current()
	if err != nil {
		return RunningTest{}, false, fmt.Errorf("cannot read the test slot: %w", err)
	}
	if !ok || slot.Workspace != t.d.Workspace {
		return RunningTest{}, false, nil
	}
	k := testKey(slot.IssueKey, slot.Repo)
	if slot.IssueKey == "" {
		k = mainTestKey(slot.ThreadTS, slot.Repo)
	}
	state, _ := t.stateOf(k)
	return RunningTest{Slot: slot, State: state}, true, nil
}

func (t *PRTest) stateOf(k string) (TestState, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.states[k]
	return s, ok
}

func (t *PRTest) Start(ctx context.Context, key domain.IssueKey, name string) (TestState, error) {
	run, err := t.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return TestState{}, fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return TestState{}, fmt.Errorf("run %s has ended", key)
	}
	project, err := runProject(t.d.Registry, run)
	if err != nil {
		return TestState{}, err
	}
	repo, ok := project.Repo(name)
	if ok && repo.Review.Mode == "local" { return TestState{}, errors.New("local-first review policy requires local-review before GitHub PR previews") }
	if !ok || !repo.Test.Enabled() {
		return TestState{}, fmt.Errorf("repo %s has no test in project %s", name, run.Product)
	}
	repos, err := t.d.Runs.Repos(ctx, key)
	if err != nil {
		return TestState{}, fmt.Errorf("cannot read the repos of run %s: %w", key, err)
	}
	i := slices.IndexFunc(repos, func(r domain.RunRepo) bool { return r.Repo == name && r.PRURL != "" })
	if i < 0 {
		return TestState{}, fmt.Errorf("repo %s has no registered PR in run %s", name, key)
	}
	ref, err := gh.ParsePRURL(repos[i].PRURL)
	if err != nil {
		return TestState{}, fmt.Errorf("cannot read the PR of %s in run %s: %w", name, key, err)
	}
	if ref.Repo != name || repos[i].Watch.State == "merged" || repos[i].Watch.State == "closed" {
		return TestState{}, fmt.Errorf("repo %s has no open registered PR in run %s", name, key)
	}
	if t.d.GH == nil {
		return TestState{}, errors.New("cannot verify the registered PR: GitHub reader is unavailable")
	}
	pr, err := t.d.GH.View(ctx, ref.URL())
	if err != nil {
		return TestState{}, fmt.Errorf("cannot verify the registered PR %s: %w", ref.URL(), err)
	}
	if pr.State != "OPEN" {
		return TestState{}, fmt.Errorf("PR %s is not open (%s)", ref.URL(), pr.State)
	}
	if err := t.Test(ctx, controllerslack.TestClick{IssueKey: string(key), PRURL: repos[i].PRURL, ChannelID: run.ChannelID}); err != nil {
		return TestState{}, err
	}
	state, ok := t.State(key, name)
	if !ok || state.Phase != TestStarting && state.Phase != TestReady {
		return TestState{}, fmt.Errorf("PR preview did not start: %s", state.Detail)
	}
	state.Detail = fmt.Sprintf("%s; %s", state.Detail, ref.URL())
	return state, nil
}

// Test takes a click on the Test button of a PR card. The click counts only when the run of the issue key is
// active, lives in the channel of the card, has a PR with that URL, and its repo has a test. The test starts only
// when the device slot is free; it runs after this call returns, and the test page shows how far it got.
func (t *PRTest) Test(ctx context.Context, click controllerslack.TestClick) error {
	run, err := t.d.Runs.FindByKey(ctx, domain.IssueKey(click.IssueKey))
	if errors.Is(err, domain.ErrNotFound) {
		log.Info().Ctx(ctx).Msgf("ignored a test of unknown run %s", click.IssueKey)
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", click.IssueKey, err)
	}
	if !run.EndedAt.IsZero() || run.ChannelID != click.ChannelID {
		log.Info().Ctx(ctx).Msgf("ignored a test of run %s from channel %s", click.IssueKey, click.ChannelID)
		return nil
	}
	repos, err := t.d.Runs.Repos(ctx, run.IssueKey)
	if err != nil {
		return fmt.Errorf("cannot read the repos of run %s: %w", run.IssueKey, err)
	}
	i := slices.IndexFunc(repos, func(r domain.RunRepo) bool { return r.PRURL == click.PRURL })
	if i < 0 {
		log.Info().Ctx(ctx).Msgf("ignored a test of %s: not a PR of run %s", click.PRURL, run.IssueKey)
		return nil
	}
	ref, err := gh.ParsePRURL(click.PRURL)
	if err != nil {
		return fmt.Errorf("cannot test the PR of run %s: %w", run.IssueKey, err)
	}
	project, err := runProject(t.d.Registry, run)
	if err != nil {
		return err
	}
	repo, ok := project.Repo(ref.Repo)
	if !ok || !repo.Test.Enabled() {
		log.Info().Ctx(ctx).Msgf("ignored a test of %s: repo %s has no test", click.PRURL, ref.Repo)
		return nil
	}
	dir := filepath.Join(t.d.WorkspaceFolder, testsFolder, fmt.Sprintf("%s-test", repo.Name))
	slot := domain.TestSlot{Workspace: t.d.Workspace, IssueKey: run.IssueKey, Repo: repo.Name, Dir: dir, Stop: repo.Test.Stop, At: t.d.Now()}
	unlock, err := t.lockTest(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	holder, claimed, err := t.d.Slots.Claim(slot)
	if err != nil {
		return fmt.Errorf("cannot claim the test slot for %s of run %s: %w", repo.Name, run.IssueKey, err)
	}
	if !claimed {
		return t.busy(ctx, run, repo.Name, click.PRURL, holder)
	}
	t.setState(testKey(run.IssueKey, repo.Name), TestState{Phase: TestStarting, Detail: "checking out the PR"})
	t.begin(testKey(run.IssueKey, repo.Name), slot, func(testCtx context.Context) {
		t.run(testCtx, run, repo, startData{slot: slot, ref: fmt.Sprintf("pull/%d/head", ref.Number), card: repos[i]})
	})
	return nil
}

// busy tells in the thread that the device runs another test, with a button that stops it and starts this one. A
// click on the test that already runs keeps its state, so its page still opens the app.
func (t *PRTest) busy(ctx context.Context, run domain.Run, repo, prURL string, holder domain.TestSlot) error {
	if holder.Of(t.d.Workspace, run.IssueKey, repo) {
		line := fmt.Sprintf("The test of %s already runs since %s. Stop it before you start it again.", repo, holder.At.UTC().Format(time.RFC3339))
		if err := t.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, line); err != nil {
			return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
		}
		return nil
	}
	line := busyLine(repo, holder)
	t.setState(testKey(run.IssueKey, repo), TestState{Phase: TestBusy, Detail: line})
	card := slackpost.BusyCard{ThreadTS: run.ThreadTS, Text: line, Action: slackpost.ReplaceTestAction,
		Value: fmt.Sprintf("%s %s", run.IssueKey, prURL)}
	if err := t.d.Slack.BusyCard(ctx, run.ChannelID, card); err != nil {
		return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	return nil
}

func busyLine(repo string, holder domain.TestSlot) string {
	return fmt.Sprintf("Did not start the test of %s: %s is under test on this device since %s.",
		repo, holder.Label(), holder.At.UTC().Format(time.RFC3339))
}

// ReplaceClick takes a click on the button of a PR test that found the device busy: it stops the test that holds
// the device and starts this one. A stop that did not happen is told in the run's thread.
func (t *PRTest) ReplaceClick(ctx context.Context, click controllerslack.TestClick) error {
	run, err := t.d.Runs.FindByKey(ctx, domain.IssueKey(click.IssueKey))
	if errors.Is(err, domain.ErrNotFound) {
		log.Info().Ctx(ctx).Msgf("ignored a test replace of unknown run %s", click.IssueKey)
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", click.IssueKey, err)
	}
	if !run.EndedAt.IsZero() || run.ChannelID != click.ChannelID {
		log.Info().Ctx(ctx).Msgf("ignored a test replace of run %s from channel %s", click.IssueKey, click.ChannelID)
		return nil
	}
	ref, err := gh.ParsePRURL(click.PRURL)
	if err != nil {
		return fmt.Errorf("cannot test the PR of run %s: %w", run.IssueKey, err)
	}
	slot, held, err := t.d.Slots.Current()
	if err != nil {
		return fmt.Errorf("cannot read the test slot: %w", err)
	}
	if held && !slot.Of(t.d.Workspace, run.IssueKey, ref.Repo) {
		if _, err := t.StopCurrent(ctx); err != nil {
			line := fmt.Sprintf("Could not stop the test of %s: %s", slot.Label(), err)
			if err := t.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, line); err != nil {
				return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
			}
			return nil
		}
	}
	return t.Test(ctx, click)
}

type startData struct {
	slot domain.TestSlot
	// ref is what the test checks out from origin: the head of the PR or the default branch.
	ref string
	// card is the run's repo row of the PR, whose card shows the test once it is up.
	card domain.RunRepo
}

// run starts the claimed test and waits until its URL answers. A failure stops what started, frees the slot, is
// shown on the test page and is told in the run's thread.
func (t *PRTest) run(ctx context.Context, run domain.Run, repo config.Repo, d startData) {
	k := testKey(run.IssueKey, repo.Name)
	logPath := fmt.Sprintf("%s.log", d.slot.Dir)
	sha, err := t.start(ctx, k, repo, d, logPath)
	if err == nil {
		d.slot.SHA = sha
		if saveErr := t.d.Slots.Save(d.slot); saveErr != nil {
			err = fmt.Errorf("cannot store the running PR preview head: %w", saveErr)
		}
	}
	appURL := t.awaitAppURL(ctx, repo)
	if t.closing(k) || (err == nil && !t.ready(k, appURL)) {
		return
	}
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("test of %s in run %s failed", repo.Name, run.IssueKey)
		t.setState(k, TestState{Phase: TestFailed, Detail: fmt.Sprintf("%s; log: %s", err, logPath)})
		if stopErr := t.abort(ctx, d.slot); stopErr != nil {
			log.Error().Ctx(ctx).Err(stopErr).Msgf("cannot stop the failed test of %s", d.slot.Label())
		}
		line := fmt.Sprintf("Test of %s failed: %s. Log: %s", repo.Name, err, logPath)
		var resourceFailure *testResourceFailure
		if errors.As(err, &resourceFailure) {
			t.startupResourceFault(ctx, d.slot, err)
			line = fmt.Sprintf("The test of %s could not start yet. The control room is handling the resource failure and recovery.", repo.Name)
		}
		if err := t.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, line); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot post the test failure to the thread of run %s", run.IssueKey)
		}
		return
	}
	t.measureReadyTest(ctx, d.slot)
	log.Info().Ctx(ctx).Msgf("test of %s in run %s is up at %s", repo.Name, run.IssueKey, appURL)
	broadcast(ctx, t.d.Channels, run.Product, fmt.Sprintf("🧪 Test of %s in %s is up: %s", repo.Name, run.IssueKey, appURL))
	prCards{slack: t.d.Slack, ownerID: t.d.OwnerID, testPages: t.d.TestPages, runs: t.d.Runs, gh: t.d.GH}.redraw(ctx, run, d.card, "", appURL)
}

func (t *PRTest) measureReadyTest(ctx context.Context, slot domain.TestSlot) {
	if attempts, ok := t.d.Slots.(ITestAttempts); ok && slot.AttemptID != "" {
		if err := attempts.SetAttemptState(slot, domain.TestAttemptReady); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot persist ready state for owner-test attempt %s", slot.AttemptID)
		}
	}
	priority, ok := t.d.Priority.(interface {
		TestReady(context.Context, domain.TestSlot) error
	})
	if !ok {
		return
	}
	if err := priority.TestReady(ctx, slot); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot measure ready memory for the test of %s", slot.Label())
	}
}

type testResourceFailure struct {
	cause error
}

func (e *testResourceFailure) Error() string {
	return e.cause.Error()
}

func (e *testResourceFailure) Unwrap() error {
	return e.cause
}

func (t *PRTest) startupResourceFault(ctx context.Context, slot domain.TestSlot, cause error) {
	if t.d.Control == nil {
		log.Error().Ctx(ctx).Msgf("no control room can recover the startup resource failure of %s", slot.Label())
		return
	}
	project := ""
	for _, p := range t.d.Registry.Projects {
		if p.HasRepo(slot.Repo) {
			project = p.SlackChannel
			break
		}
	}
	faultCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(t.d.StopTimeout, 5*time.Second))
	defer cancel()
	line := fmt.Sprintf("autopilot test startup fault %s: %s. Thread %s/%s; original start %s; original deadline %s. Recover resources and retry the original authorized test through the native lifecycle. The owner takes no infrastructure action.",
		slot.Label(), cause, slot.CardChannel, slot.ThreadTS, slot.At.UTC().Format(time.RFC3339Nano), slot.ExpiresAt().UTC().Format(time.RFC3339Nano))
	if err := t.d.Control.Send(faultCtx, project, line); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot queue the startup resource fault of %s", slot.Label())
	}
}

// abort stops what a failed start left in the checkout of the slot and frees the slot.
func (t *PRTest) abort(ctx context.Context, slot domain.TestSlot) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.d.StopTimeout)
	defer cancel()
	_, err := t.stopSlot(stopCtx, slot, domain.TestAttemptFailed)
	return err
}

// start checks out the ref of the test, runs its start command and waits until the app answers. It returns the
// commit it started; each step is the state of the test key k.
func (t *PRTest) start(ctx context.Context, k string, repo config.Repo, d startData, logPath string) (string, error) {
	if attempts, ok := t.d.Slots.(ITestAttempts); ok && d.slot.AttemptID != "" {
		if err := attempts.SetAttemptState(d.slot, domain.TestAttemptStarting); err != nil {
			return "", fmt.Errorf("cannot persist owner-test startup: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(d.slot.Dir), 0o700); err != nil {
		return "", fmt.Errorf("cannot make the tests folder: %w", err)
	}
	sha, err := t.d.Git.CheckoutRef(ctx, t.d.RepoPath(repo.Name), d.slot.Dir, d.ref)
	if err != nil {
		return "", fmt.Errorf("cannot check out %s: %w", d.ref, err)
	}
	if err := t.d.Priority.ForTest(ctx); err != nil {
		return "", &testResourceFailure{cause: fmt.Errorf("cannot grant priority to the owner's test: %w", err)}
	}
	if err := t.waitMemory(ctx, d.slot); err != nil {
		return "", err
	}
	if t.d.Cleanup != "" {
		if err := t.d.Shell.RunIn(ctx, d.slot.Dir, logPath, t.d.Cleanup); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot clean up old builds before the test of %s", repo.Name)
		}
	}
	t.setState(k, TestState{Phase: TestStarting, Detail: "building and starting the app"})
	if err := t.d.Shell.RunIn(ctx, d.slot.Dir, logPath, repo.Test.Start); err != nil {
		return "", fmt.Errorf("the start command failed: %w", err)
	}
	t.setState(k, TestState{Phase: TestStarting, Detail: "waiting for the app to answer"})
	for {
		if t.answers(ctx, repo.Test.Probe()) {
			return sha, nil
		}
		if err := t.d.Sleep(ctx, t.d.PollInterval); err != nil {
			return "", fmt.Errorf("the app at %s did not answer in time", repo.Test.Probe())
		}
	}
}

func (t *PRTest) waitMemory(ctx context.Context, slot domain.TestSlot) error {
	for poll := 0; ; poll++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		required := uint64(minTestMemory)
		if priority, ok := t.d.Priority.(interface {
			TestStartMemory(context.Context, domain.TestSlot) (uint64, error)
		}); ok {
			var err error
			if required, err = priority.TestStartMemory(ctx, slot); err != nil {
				return &testResourceFailure{cause: fmt.Errorf("cannot determine the test startup memory: %w", err)}
			}
			if required == 0 {
				return &testResourceFailure{cause: errors.New("the test startup memory requirement is unknown")}
			}
		}
		free, err := t.d.FreeMemory()
		if err != nil {
			return &testResourceFailure{cause: fmt.Errorf("cannot read the free memory: %w", err)}
		}
		if free >= required {
			return nil
		}
		if err := t.d.Priority.ForTest(ctx); err != nil {
			return &testResourceFailure{cause: fmt.Errorf("cannot reclaim owned work for test startup: %w", err)}
		}
		if poll == memoryPolls {
			failure := &testResourceFailure{cause: fmt.Errorf("only %d MiB of memory is free; test startup and its safety reserve require %d MiB", free>>20, (required+(1<<20)-1)>>20)}
			if t.d.Control == nil {
				return failure
			}
			t.startupResourceFault(ctx, slot, failure)
			k := testKey(slot.IssueKey, slot.Repo)
			if slot.IssueKey == "" { k = mainTestKey(slot.ThreadTS, slot.Repo) }
			t.setState(k, TestState{Phase: TestStarting, Detail: "waiting for resources; control-room recovery is queued"})
		}
		if err := t.d.Sleep(ctx, t.d.PollInterval); err != nil {
			return err
		}
	}
}

// MainTest is an owner's test command: the default branch of a repo, told in the thread of the command.
type MainTest struct {
	ChannelID string
	ThreadTS  string
	Repo      config.Repo
	OriginalStart time.Time
}

func (t *PRTest) RetryMain(ctx context.Context, m MainTest) (bool, error) {
	if !m.OriginalStart.IsZero() { return false, errors.New("retry does not accept caller start times") }
	if !m.Repo.Test.Enabled() || m.ChannelID == "" || m.ThreadTS == "" { return false, errors.New("retry requires its original test source") }
	ctx, cancel := context.WithTimeout(ctx, t.d.StopTimeout)
	defer cancel()
	unlock, err := t.lockTest(ctx)
	if err != nil { return false, err }
	defer unlock()
	attempts, ok := t.d.Slots.(ITestAttempts)
	if !ok { return false, errors.New("durable original owner-test attempt storage is unavailable") }
	source := domain.TestSlot{Workspace: t.d.Workspace, CardChannel: m.ChannelID, ThreadTS: m.ThreadTS, Repo: m.Repo.Name,
		Dir: filepath.Join(t.d.WorkspaceFolder, testsFolder, fmt.Sprintf("%s-test", m.Repo.Name)), Stop: m.Repo.Test.Stop}
	if _, held, err := t.d.Slots.Current(); err != nil {
		return false, fmt.Errorf("cannot inspect the retry test slot: %w", err)
	} else if !held && t.answers(ctx, m.Repo.Test.Probe()) {
		return false, errors.New("an unowned app already answers; retry cannot start a duplicate")
	}
	slot, claimed, err := attempts.RetryClaim(source, t.d.Now())
	if err != nil { return false, fmt.Errorf("cannot claim the original failed attempt: %w", err) }
	if !claimed { return true, nil }
	k := mainTestKey(slot.ThreadTS, slot.Repo)
	t.setState(k, TestState{Phase: TestStarting, Detail: "retrying the original failed owner-test attempt"})
	t.begin(k, slot, func(testCtx context.Context) { t.runMain(testCtx, m, slot) })
	return true, nil
}

// TestMain starts the default branch of the repo of a test command. It reports false when the device runs another
// test, which it tells in the thread with a button that stops that test and starts this one. The test runs after this call returns: the thread gets a card with the app
// and a Stop test button once the app answers, or the failure.
func (t *PRTest) TestMain(ctx context.Context, m MainTest) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, t.d.StopTimeout)
	defer cancel()
	unlock, err := t.lockTest(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	dir := filepath.Join(t.d.WorkspaceFolder, testsFolder, fmt.Sprintf("%s-test", m.Repo.Name))
	slot := domain.TestSlot{Workspace: t.d.Workspace, Repo: m.Repo.Name, ThreadTS: m.ThreadTS, Dir: dir, Stop: m.Repo.Test.Stop, At: t.d.Now(), CardChannel: m.ChannelID}
	if !m.OriginalStart.IsZero() {
		return false, errors.New("caller-supplied original start times are not accepted; retry must load the durable attempt")
	}
	if _, ok := t.d.Slots.(ITestAttempts); ok { slot.AttemptID = uuid.NewString() }
	holder, claimed, err := t.d.Slots.Claim(slot)
	if err != nil {
		return false, fmt.Errorf("cannot claim the test slot for %s: %w", m.Repo.Name, err)
	}
	if !claimed && holder.OfThread(t.d.Workspace, m.ThreadTS, m.Repo.Name) && holder.CardChannel == m.ChannelID {
		// a redelivered command whose test already holds the slot
		return true, nil
	}
	sameApp := !claimed && holder.Workspace == t.d.Workspace && holder.IssueKey == "" && holder.Repo == m.Repo.Name
	if sameApp && t.dead(ctx, mainTestKey(holder.ThreadTS, holder.Repo), m.Repo) {
		log.Warn().Ctx(ctx).Msgf("the app of the test of %s is dead: the test starts again in thread %s", holder.Label(), m.ThreadTS)
		if err := t.abort(ctx, holder); err != nil {
			return false, fmt.Errorf("cannot stop the previous dead test: %w", err)
		}
		slot.At = holder.At
		t.closeDeadCards(ctx, holder)
		if holder, claimed, err = t.d.Slots.Claim(slot); err != nil {
			return false, fmt.Errorf("cannot claim the test slot for %s: %w", m.Repo.Name, err)
		}
		sameApp = false
	}
	if sameApp {
		// the same app is under test already: its card again, here, so the owner need not look for the first thread
		appURL := t.appURL(m.Repo)
		ts, err := t.d.Slack.TestCard(ctx, m.ChannelID, repeatCard(holder, m.ThreadTS, m.Repo, appURL))
		if err != nil {
			return false, fmt.Errorf("cannot post the running test of %s to thread %s: %w", m.Repo.Name, m.ThreadTS, err)
		}
		holder.Repeats = append(holder.Repeats, domain.TestCardRef{ChannelID: m.ChannelID, ThreadTS: m.ThreadTS, TS: ts})
		if err := t.d.Slots.Save(holder); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot store the repeated card of the test of %s: a restarted service cannot redraw it", holder.Label())
		}
		return false, nil
	}
	if !claimed {
		card := slackpost.BusyCard{ThreadTS: m.ThreadTS, Text: busyLine(m.Repo.Name, holder), Action: slackpost.ReplaceMainTestAction,
			Value: fmt.Sprintf("%s %s", m.ThreadTS, m.Repo.Name)}
		if err := t.d.Slack.BusyCard(ctx, m.ChannelID, card); err != nil {
			return false, fmt.Errorf("cannot post to the thread of the test of %s: %w", m.Repo.Name, err)
		}
		return false, nil
	}
	t.setState(mainTestKey(m.ThreadTS, m.Repo.Name), TestState{Phase: TestStarting, Detail: "checking out the default branch"})
	line := fmt.Sprintf("🧪 Starting the test of %s on %s. Reply with each bug you find; reply fix to start the work on them.",
		m.Repo.Name, m.Repo.DefaultBranch)
	if err := t.d.Slack.Thread(ctx, m.ChannelID, m.ThreadTS, line); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot post the start of the test of %s to thread %s", m.Repo.Name, m.ThreadTS)
	}
	t.begin(mainTestKey(m.ThreadTS, m.Repo.Name), slot, func(testCtx context.Context) {
		t.runMain(testCtx, m, slot)
	})
	return true, nil
}

// runMain starts the claimed default branch test and posts its card once the app answers. A failure stops what
// started, frees the slot and is told in the thread.
func (t *PRTest) runMain(ctx context.Context, m MainTest, slot domain.TestSlot) {
	k := mainTestKey(m.ThreadTS, m.Repo.Name)
	logPath := fmt.Sprintf("%s.log", slot.Dir)
	sha, err := t.start(ctx, k, m.Repo, startData{slot: slot, ref: m.Repo.DefaultBranch}, logPath)
	appURL := t.awaitAppURL(ctx, m.Repo)
	if t.closing(k) || (err == nil && !t.ready(k, appURL)) {
		return
	}
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("test of %s on %s failed", m.Repo.Name, m.Repo.DefaultBranch)
		t.setState(k, TestState{Phase: TestFailed, Detail: fmt.Sprintf("%s; log: %s", err, logPath)})
		if stopErr := t.abort(ctx, slot); stopErr != nil {
			log.Error().Ctx(ctx).Err(stopErr).Msgf("cannot stop the failed test of %s", slot.Label())
		}
		line := fmt.Sprintf("Test of %s failed: %s. Log: %s", m.Repo.Name, err, logPath)
		var resourceFailure *testResourceFailure
		if errors.As(err, &resourceFailure) {
			t.startupResourceFault(ctx, slot, err)
			line = fmt.Sprintf("The test of %s could not start yet. The control room is handling the resource failure and recovery.", m.Repo.Name)
		}
		if err := t.d.Slack.Thread(ctx, m.ChannelID, m.ThreadTS, line); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot post the test failure to thread %s", m.ThreadTS)
		}
		return
	}
	t.measureReadyTest(ctx, slot)
	log.Info().Ctx(ctx).Msgf("test of %s on %s is up at %s", m.Repo.Name, m.Repo.DefaultBranch, appURL)
	card := mainTestCard(m.ThreadTS, m.Repo, sha, appURL)
	ts, err := t.d.Slack.TestCard(ctx, m.ChannelID, card)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot post the card of the test of %s to thread %s", m.Repo.Name, m.ThreadTS)
		return
	}
	if product, ok := ownerOfRepo(t.d.Registry, m.Repo.Name); ok {
		broadcast(ctx, t.d.Channels, product, card.Text)
	}
	t.mu.Lock()
	t.cards[k] = postedTestCard{channelID: m.ChannelID, ts: ts, card: card}
	t.mu.Unlock()
	slot.CardChannel, slot.CardTS, slot.SHA = m.ChannelID, ts, sha
	// a repeated test command may have posted the card in another thread while the test started
	if current, ok, err := t.d.Slots.Current(); err == nil && ok && current.SameTest(slot) {
		slot.Repeats = current.Repeats
	}
	if err := t.d.Slots.Save(slot); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot store the card of the test of %s: a restarted service cannot redraw it", slot.Label())
	}
}

// mainTestCard is the card of a running default branch test; sha is empty when the commit is unknown.
func mainTestCard(threadTS string, repo config.Repo, sha, appURL string) slackpost.TestCard {
	text := fmt.Sprintf("🧪 Test of %s on %s is up: %s", repo.Name, repo.DefaultBranch, appURL)
	if sha != "" {
		text = fmt.Sprintf("🧪 Test of %s on %s (%s) is up: %s", repo.Name, repo.DefaultBranch, domain.ShortSHA(sha), appURL)
	}
	return slackpost.TestCard{ThreadTS: threadTS, Repo: repo.Name, AppURL: appURL, Text: text}
}

// repeatCard shows the running default branch test of slot again in the thread threadTS.
func repeatCard(slot domain.TestSlot, threadTS string, repo config.Repo, appURL string) slackpost.TestCard {
	text := fmt.Sprintf("🧪 The test of %s on %s already runs since %s: %s", repo.Name, repo.DefaultBranch,
		slot.At.UTC().Format(time.RFC3339), appURL)
	return slackpost.TestCard{ThreadTS: threadTS, Repo: repo.Name, AppURL: appURL, Text: text, TestThreadTS: slot.ThreadTS}
}

// deadProbes is how many probes in a row an app must miss before its test counts as dead.
const deadProbes = 3

// dead reports whether the app of the running test k answers no more, as after a restart of the device. A test that
// still starts is not dead.
func (t *PRTest) dead(ctx context.Context, k string, repo config.Repo) bool {
	t.mu.Lock()
	starting := t.starts[k] != nil
	t.mu.Unlock()
	if starting {
		return false
	}
	for probe := 1; ; probe++ {
		if t.answers(ctx, repo.Test.Probe()) {
			return false
		}
		if probe == deadProbes {
			return true
		}
		if err := t.d.Sleep(ctx, t.d.PollInterval); err != nil {
			return false
		}
	}
}

// closeDeadCards takes the buttons off the cards of a default branch test whose app died.
func (t *PRTest) closeDeadCards(ctx context.Context, slot domain.TestSlot) {
	t.mu.Lock()
	delete(t.cards, mainTestKey(slot.ThreadTS, slot.Repo))
	t.mu.Unlock()
	const state = "The app stopped. A new test starts."
	if slot.CardTS != "" {
		card := slackpost.TestCard{Repo: slot.Repo, Text: fmt.Sprintf("🧪 Test of %s", slot.Label()), State: state}
		if err := t.d.Slack.UpdateTestCard(ctx, slot.CardChannel, slot.CardTS, card); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot redraw the card of the dead test of %s", slot.Label())
		}
	}
	t.closeRepeats(ctx, slot, state)
}

// closeRepeats puts state in place of the buttons of the repeated cards of a default branch test.
func (t *PRTest) closeRepeats(ctx context.Context, slot domain.TestSlot, state string) {
	for _, ref := range slot.Repeats {
		card := slackpost.TestCard{Repo: slot.Repo, Text: fmt.Sprintf("🧪 Test of %s", slot.Label()), State: state}
		if err := t.d.Slack.UpdateTestCard(ctx, ref.ChannelID, ref.TS, card); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot redraw the repeated card of the test of %s", slot.Label())
		}
	}
}

// holds reports whether the device still runs the test of slot.
func (t *PRTest) holds(ctx context.Context, slot domain.TestSlot) bool {
	current, ok, err := t.d.Slots.Current()
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the test slot: the test of %s keeps its old card", slot.Label())
		return false
	}
	return ok && current.SameTest(slot) && current.At.Equal(slot.At)
}

// appURLWait is how long a card waits for the tunnel of its app to open.
const appURLWait = 2 * time.Minute

// awaitAppURL is appURL once the tunnel of repo is open, so a card shows no address that only the device reaches.
func (t *PRTest) awaitAppURL(ctx context.Context, repo config.Repo) string {
	if t.d.AppURLs != nil {
		waitCtx, cancel := context.WithTimeout(ctx, appURLWait)
		defer cancel()
		t.d.AppURLs.Await(waitCtx, repo.Name)
	}
	return t.appURL(repo)
}

// appURL is the address of the test app of repo: its tunnel, or its test URL.
func (t *PRTest) appURL(repo config.Repo) string {
	if t.d.AppURLs == nil {
		return repo.Test.URL
	}
	if u, ok := t.d.AppURLs.Get(repo.Name); ok {
		return u
	}
	return repo.Test.URL
}

// Resume takes over the test that a former service of this workspace left running on the device. The test page
// shows it as up, and its card gets this service's app address, because a quick tunnel gets a new address on each
// start. A default branch test whose card is unknown gets a new card in its thread; channels maps each served
// channel to its project. A test whose app died, as after a restart of the device, starts again. Resume waits for
// the tunnel of the app. Every failure is logged: the test itself keeps running.
func (t *PRTest) Resume(ctx context.Context, channels map[string]config.Project) {
	slot, ok, err := t.d.Slots.Current()
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot read the test slot: a running test keeps its old card")
		return
	}
	if !ok || slot.Workspace != t.d.Workspace {
		return
	}
	if slot.Expired(t.d.Now()) {
		if _, err := t.CheckExpiry(ctx); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot expire the restored test of %s", slot.Label())
		}
		return
	}
	if slot.AttemptID != "" {
		attempts, supported := t.d.Slots.(ITestAttempts)
		if !supported { log.Error().Ctx(ctx).Msg("cannot resume a bound test without its attempt store"); return }
		a, found, err := attempts.Attempt(slot)
		if err != nil || !found || a.Slot.AttemptID != slot.AttemptID || !a.Slot.At.Equal(slot.At) {
			log.Error().Ctx(ctx).Err(err).Msg("cannot verify the resumed owner-test attempt")
			return
		}
		if a.State == domain.TestAttemptFailed || a.State == domain.TestAttemptUserStopped || a.State == domain.TestAttemptExpired {
			stopCtx, cancel := context.WithTimeout(ctx, t.d.StopTimeout)
			defer cancel()
			unlock, err := t.lockTest(stopCtx)
			if err != nil { log.Error().Ctx(ctx).Err(err).Msg("cannot enter terminal owner-test cleanup"); return }
			defer unlock()
			if _, err := t.stopSlot(stopCtx, slot, a.State); err != nil {
				log.Error().Ctx(ctx).Err(err).Msg("terminal owner-test cleanup keeps its guarded slot")
			}
			return
		}
	}
	t.testChanged()
	if slot.IssueKey != "" {
		t.resumePR(ctx, slot)
		return
	}
	t.resumeMain(ctx, slot, channels)
}

func (t *PRTest) resumePR(ctx context.Context, slot domain.TestSlot) {
	run, err := t.d.Runs.FindByKey(ctx, slot.IssueKey)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot find run %s: the test of %s keeps its old card", slot.IssueKey, slot.Label())
		return
	}
	project, err := runProject(t.d.Registry, run)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("the test of %s keeps its old card", slot.Label())
		return
	}
	repo, ok := project.Repo(slot.Repo)
	if !ok {
		log.Warn().Ctx(ctx).Msgf("repo %s is not in project %s: the test of %s keeps its old card", slot.Repo, run.Product, slot.Label())
		return
	}
	repos, err := t.d.Runs.Repos(ctx, run.IssueKey)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the repos of run %s: the test of %s keeps its old card", run.IssueKey, slot.Label())
		return
	}
	i := slices.IndexFunc(repos, func(r domain.RunRepo) bool { return r.Repo == slot.Repo })
	if i < 0 {
		return
	}
	k := testKey(slot.IssueKey, slot.Repo)
	if t.dead(ctx, k, repo) {
		ref, err := gh.ParsePRURL(repos[i].PRURL)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot start the dead test of %s again", slot.Label())
			return
		}
		unlock, err := t.lockTest(ctx)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot restore the test of %s", slot.Label())
			return
		}
		defer unlock()
		if !t.holds(ctx, slot) || slot.Expired(t.d.Now()) {
			return
		}
		log.Warn().Ctx(ctx).Msgf("the app of the test of %s is dead: the test starts again", slot.Label())
		t.setState(k, TestState{Phase: TestStarting, Detail: "checking out the PR"})
		t.begin(k, slot, func(testCtx context.Context) {
			t.run(testCtx, run, repo, startData{slot: slot, ref: fmt.Sprintf("pull/%d/head", ref.Number), card: repos[i]})
		})
		return
	}
	appURL := t.awaitAppURL(ctx, repo)
	if !t.holds(ctx, slot) {
		return
	}
	t.setState(k, TestState{Phase: TestReady, Detail: "the app answers", URL: appURL})
	t.measureReadyTest(ctx, slot)
	prCards{slack: t.d.Slack, ownerID: t.d.OwnerID, testPages: t.d.TestPages, runs: t.d.Runs, gh: t.d.GH}.redraw(ctx, run, repos[i], "", appURL)
	log.Info().Ctx(ctx).Msgf("resumed the test of %s at %s", slot.Label(), appURL)
}

func (t *PRTest) resumeMain(ctx context.Context, slot domain.TestSlot, channels map[string]config.Project) {
	channelID := slot.CardChannel
	var repo config.Repo
	found := false
	for id, project := range channels {
		if channelID != "" && id != channelID {
			continue
		}
		if r, ok := project.Repo(slot.Repo); ok && r.Test.Enabled() {
			channelID, repo, found = id, r, true
			break
		}
	}
	if !found {
		log.Warn().Ctx(ctx).Msgf("no served project tests repo %s: the test of %s keeps its old card", slot.Repo, slot.Label())
		return
	}
	k := mainTestKey(slot.ThreadTS, slot.Repo)
	if t.dead(ctx, k, repo) {
		unlock, err := t.lockTest(ctx)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot restore the test of %s", slot.Label())
			return
		}
		defer unlock()
		if !t.holds(ctx, slot) || slot.Expired(t.d.Now()) {
			return
		}
		log.Warn().Ctx(ctx).Msgf("the app of the test of %s is dead: the test starts again", slot.Label())
		t.setState(k, TestState{Phase: TestStarting, Detail: "checking out the default branch"})
		t.closeDeadCards(ctx, slot)
		slot.CardChannel, slot.CardTS, slot.SHA, slot.Repeats = channelID, "", "", nil
		if err := t.d.Slots.Save(slot); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot store the new start of the test of %s", slot.Label())
		}
		t.begin(k, slot, func(testCtx context.Context) {
			t.runMain(testCtx, MainTest{ChannelID: channelID, ThreadTS: slot.ThreadTS, Repo: repo}, slot)
		})
		return
	}
	appURL := t.awaitAppURL(ctx, repo)
	if !t.holds(ctx, slot) {
		return
	}
	t.setState(k, TestState{Phase: TestReady, Detail: "the app answers", URL: appURL})
	t.measureReadyTest(ctx, slot)
	card := mainTestCard(slot.ThreadTS, repo, slot.SHA, appURL)
	ts := slot.CardTS
	if ts != "" {
		if err := t.d.Slack.UpdateTestCard(ctx, channelID, ts, card); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot redraw the card of the test of %s", slot.Label())
		}
	} else {
		posted, err := t.d.Slack.TestCard(ctx, channelID, card)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot post a new card of the test of %s", slot.Label())
			return
		}
		ts = posted
		slot.CardChannel, slot.CardTS = channelID, ts
		if err := t.d.Slots.Save(slot); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot store the card of the test of %s", slot.Label())
		}
	}
	for _, ref := range slot.Repeats {
		if err := t.d.Slack.UpdateTestCard(ctx, ref.ChannelID, ref.TS, repeatCard(slot, ref.ThreadTS, repo, appURL)); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot redraw the repeated card of the test of %s", slot.Label())
		}
	}
	t.mu.Lock()
	t.cards[k] = postedTestCard{channelID: channelID, ts: ts, card: card}
	t.mu.Unlock()
	log.Info().Ctx(ctx).Msgf("resumed the test of %s at %s", slot.Label(), appURL)
}

// StopMain stops the default branch test that the test command in the thread started, frees the device slot and
// shows the stop on its card. It reports false when the slot holds no such test; a test that still starts is
// refused with ErrTestStarting.
func (t *PRTest) StopMain(ctx context.Context, channelID, threadTS, repo string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, t.d.StopTimeout)
	defer cancel()
	unlock, err := t.lockTest(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	if state, _ := t.stateOf(mainTestKey(threadTS, repo)); state.Phase == TestStarting {
		return false, ErrTestStarting
	}
	return t.stopMain(ctx, channelID, threadTS, repo)
}

func (t *PRTest) stopMain(ctx context.Context, channelID, threadTS, repo string) (bool, error) {
	slot, ok, err := t.d.Slots.Current()
	if err != nil {
		return false, fmt.Errorf("cannot read the test slot: %w", err)
	}
	if !ok || !slot.OfThread(t.d.Workspace, threadTS, repo) || slot.AttemptID != "" && channelID != "" && slot.CardChannel != channelID {
		if attempts, supported := t.d.Slots.(ITestAttempts); supported {
			canceled, err := attempts.CancelAttempts(domain.TestSlot{Workspace: t.d.Workspace, CardChannel: channelID, ThreadTS: threadTS, Repo: repo})
			if err != nil { return false, fmt.Errorf("cannot revoke failed owner-test retries: %w", err) }
			if canceled { t.setState(mainTestKey(threadTS, repo), TestState{Phase: TestStopped, Detail: "failed owner test was stopped"}) }
			return canceled, nil
		}
		return false, nil
	}
	k := mainTestKey(threadTS, repo)
	stopped, err := t.stopSlot(ctx, slot, domain.TestAttemptUserStopped)
	if err != nil || !stopped {
		return stopped, err
	}
	t.setState(k, TestState{Phase: TestStopped, Detail: "the test was stopped"})
	log.Info().Ctx(ctx).Msgf("stopped the test of %s from thread %s", slot.Label(), threadTS)
	t.mu.Lock()
	posted, ok := t.cards[k]
	delete(t.cards, k)
	t.mu.Unlock()
	if !ok && slot.CardTS != "" {
		posted = postedTestCard{channelID: slot.CardChannel, ts: slot.CardTS, card: slackpost.TestCard{ThreadTS: slot.ThreadTS, Repo: slot.Repo, Text: fmt.Sprintf("Test of %s", slot.Label())}}
		ok = true
	}
	if channelID == "" {
		channelID = posted.channelID
	}
	if ok {
		posted.card.State = fmt.Sprintf("Stopped the test of %s.", repo)
		if err := t.d.Slack.UpdateTestCard(ctx, channelID, posted.ts, posted.card); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot redraw the card of the stopped test of %s", slot.Label())
		}
	}
	t.closeRepeats(ctx, slot, fmt.Sprintf("Stopped the test of %s.", repo))
	return true, nil
}

// StopMainClick takes a click on the Stop test button of a default branch test. The clicked card loses its buttons
// when the test stopped or no longer runs; a stop that failed is told in the thread.
func (t *PRTest) StopMainClick(ctx context.Context, click controllerslack.StopMainTestClick) error {
	stopped, err := t.StopMain(ctx, click.ChannelID, click.ThreadTS, click.Repo)
	var line string
	switch {
	case errors.Is(err, ErrTestStarting):
		line = fmt.Sprintf("The test of %s is still starting. Stop it when it is up or has failed.", click.Repo)
	case err != nil:
		line = fmt.Sprintf("Could not stop the test of %s: %s", click.Repo, err)
	default:
		state := fmt.Sprintf("Stopped the test of %s.", click.Repo)
		if !stopped {
			state = fmt.Sprintf("The test of %s is stopped.", click.Repo)
		}
		if err := t.d.Slack.CloseTestCard(ctx, click.ChannelID, click.MessageTS, click.CardText, state); err != nil {
			return fmt.Errorf("cannot close the card of the test of %s in thread %s: %w", click.Repo, click.ThreadTS, err)
		}
		return nil
	}
	if err := t.d.Slack.Thread(ctx, click.ChannelID, click.ThreadTS, line); err != nil {
		return fmt.Errorf("cannot post to thread %s: %w", click.ThreadTS, err)
	}
	return nil
}

// Stop stops the test of the repo of a run and frees the device slot. It reports false when the slot holds no
// test of that repo; a test that still starts is refused with ErrTestStarting.
func (t *PRTest) Stop(ctx context.Context, key domain.IssueKey, repo string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, t.d.StopTimeout)
	defer cancel()
	unlock, err := t.lockTest(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	if state, _ := t.State(key, repo); state.Phase == TestStarting {
		return false, ErrTestStarting
	}
	return t.stop(ctx, key, repo)
}

func (t *PRTest) stop(ctx context.Context, key domain.IssueKey, repo string) (bool, error) {
	slot, ok, err := t.d.Slots.Current()
	if err != nil {
		return false, fmt.Errorf("cannot read the test slot: %w", err)
	}
	if !ok || !slot.Of(t.d.Workspace, key, repo) {
		return false, nil
	}
	if t.d.Reviews != nil {
		if err := t.d.Reviews.Stop(ctx, key, repo); err != nil {
			return false, fmt.Errorf("cannot close the document review before stopping its preview: %w", err)
		}
	}
	stopped, err := t.stopSlot(ctx, slot, domain.TestAttemptUserStopped)
	if err != nil || !stopped {
		return stopped, err
	}
	t.setState(testKey(key, repo), TestState{Phase: TestStopped, Detail: "the test was stopped"})
	log.Info().Ctx(ctx).Msgf("stopped the test of %s in run %s", repo, key)
	t.showTestButton(ctx, key, repo)
	return true, nil
}

// showTestButton draws the PR card of the repo of a run with its Test button again. The card is only a view, so a
// failure is logged.
func (t *PRTest) showTestButton(ctx context.Context, key domain.IssueKey, repo string) {
	run, err := t.d.Runs.FindByKey(ctx, key)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot find run %s: its PR card keeps the Stop test button", key)
		return
	}
	repos, err := t.d.Runs.Repos(ctx, key)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the repos of run %s: its PR card keeps the Stop test button", key)
		return
	}
	i := slices.IndexFunc(repos, func(r domain.RunRepo) bool { return r.Repo == repo })
	if i < 0 {
		return
	}
	prCards{slack: t.d.Slack, ownerID: t.d.OwnerID, testPages: t.d.TestPages, runs: t.d.Runs, gh: t.d.GH}.redraw(ctx, run, repos[i], "", "")
}

// StopClick takes a click on the Stop test button of a started test. The PR card gets its Test button back when the
// test stopped or no longer runs; a stop that failed is told in the run's thread.
func (t *PRTest) StopClick(ctx context.Context, click controllerslack.StopTestClick) error {
	run, err := t.d.Runs.FindByKey(ctx, domain.IssueKey(click.IssueKey))
	if errors.Is(err, domain.ErrNotFound) {
		log.Info().Ctx(ctx).Msgf("ignored a test stop of unknown run %s", click.IssueKey)
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", click.IssueKey, err)
	}
	if run.ChannelID != click.ChannelID {
		log.Info().Ctx(ctx).Msgf("ignored a test stop of run %s from channel %s", click.IssueKey, click.ChannelID)
		return nil
	}
	stopped, err := t.Stop(ctx, run.IssueKey, click.Repo)
	var line string
	switch {
	case errors.Is(err, ErrTestStarting):
		line = fmt.Sprintf("The test of %s is still starting. Stop it when it is up or has failed.", click.Repo)
	case err != nil:
		line = fmt.Sprintf("Could not stop the test of %s: %s", click.Repo, err)
	case stopped:
		return nil
	default:
		t.showTestButton(ctx, run.IssueKey, click.Repo)
		return nil
	}
	if err := t.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, line); err != nil {
		return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	return nil
}

// answers reports whether the app at url sends any answer but a server error.
func (t *PRTest) answers(ctx context.Context, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := t.d.HTTP.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode < http.StatusInternalServerError
}

func (t *PRTest) setState(k string, s TestState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.states[k] = s
}

func testKey(key domain.IssueKey, repo string) string {
	return fmt.Sprintf("%s/%s", key, repo)
}

// mainTestKey is the test key of a default branch test; a thread ts holds a dot, which no issue key does.
func mainTestKey(threadTS, repo string) string {
	return fmt.Sprintf("%s/%s", threadTS, repo)
}

// ownerOfRepo is the Slack channel name of the one project that has the repo; a repo name in two projects has none.
func ownerOfRepo(registry config.Registry, repo string) (string, bool) {
	var owners []string
	for _, p := range registry.Projects {
		if _, ok := p.Repo(repo); ok {
			owners = append(owners, p.SlackChannel)
		}
	}
	if len(owners) != 1 {
		return "", false
	}
	return owners[0], true
}
