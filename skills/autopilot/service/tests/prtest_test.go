package tests

import (
	"context"
	"encoding/json"
	"sync"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/shell"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	prHeadFile    = "feature.txt"
	prHeadContent = "from the PR"
	plenty        = 8 << 30
	testPageBase  = "https://page.example"
)

type PRTestTestSuite struct {
	statusBase
	workspace string
	app       *httptest.Server
	free      uint64
	slots     string
	priority  *testPriority
}

// testPriority counts the tests that took the QA lane; freeze runs on each call, as the freed memory.
type testPriority struct {
	mu     sync.Mutex
	calls  int
	freeze func()
}

func (p *testPriority) ForTest(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.freeze != nil {
		p.freeze()
	}
	return nil
}

func (p *testPriority) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func TestPRTestTestSuite(t *testing.T) {
	suite.Run(t, new(PRTestTestSuite))
}

func (s *PRTestTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.workspace = s.T().TempDir()
	s.free = plenty
	s.priority = &testPriority{}
	s.slots = s.T().TempDir()
	s.app = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	s.T().Cleanup(s.app.Close)
	s.makeRepoWithPR()
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, prRepo, prURL, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRCard(s.Ctx, statusRunKey, prRepo, domain.PRCard{TS: prCardTS, Text: prCardText}, s.Clock.Now()))
}

// prRepoSeed is a ready origin and its clone that each test of a suite copies instead of running git again.
type prRepoSeed struct {
	origin string
	clone  string
}

var prSeed *prRepoSeed

// seedPRRepo builds the origin of makeRepoWithPR once in dir; withArticle also commits the reviewed article to the PR.
func seedPRRepo(dir string, git func(dir string, args ...string), withArticle bool) *prRepoSeed {
	origin := filepath.Join(dir, "origin")
	clone := filepath.Join(dir, "clone")
	git("", "init", "-q", "-b", "main", origin)
	git(origin, "commit", "-q", "--allow-empty", "-m", "main")
	git(origin, "switch", "-q", "-c", "pr")
	if err := os.WriteFile(filepath.Join(origin, prHeadFile), []byte(prHeadContent), 0o644); err != nil {
		panic(err)
	}
	git(origin, "add", prHeadFile)
	git(origin, "commit", "-q", "-m", "pr")
	git(origin, "update-ref", "refs/pull/7/head", "pr")
	git(origin, "switch", "-q", "main")
	git("", "clone", "-q", origin, clone)
	if withArticle {
		git(origin, "switch", "-q", "pr")
		if err := os.MkdirAll(filepath.Join(origin, "content"), 0o700); err != nil {
			panic(err)
		}
		if err := os.WriteFile(filepath.Join(origin, reviewedArticle), []byte(reviewedContent), 0o600); err != nil {
			panic(err)
		}
		git(origin, "add", reviewedArticle)
		git(origin, "commit", "-q", "-m", "draft for review")
		git(origin, "update-ref", "refs/pull/7/head", "pr")
		git(origin, "switch", "-q", "main")
	}
	return &prRepoSeed{origin: origin, clone: clone}
}

func (s *PRTestTestSuite) SetupSuite() {
	prSeed = seedPRRepo(s.T().TempDir(), s.git, false)
}

func (s *PRTestTestSuite) TearDownSuite() {
	prSeed = nil
}

// makeRepoWithPR makes origin with a main commit and the head of PR 7 on refs/pull/7/head, and the repo
// checkout of the workspace as its clone.
func (s *PRTestTestSuite) makeRepoWithPR() {
	seed := prSeed
	if seed == nil {
		seed = seedPRRepo(s.T().TempDir(), s.git, false)
	}
	origin := filepath.Join(s.T().TempDir(), "origin")
	clone := filepath.Join(s.workspace, prRepo)
	s.Require().NoError(os.CopyFS(origin, os.DirFS(seed.origin)))
	s.Require().NoError(os.CopyFS(clone, os.DirFS(seed.clone)))
	cfgPath := filepath.Join(clone, ".git", "config")
	raw, err := os.ReadFile(cfgPath)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(cfgPath, []byte(strings.ReplaceAll(string(raw), seed.origin, origin)), 0o644))
}

func (s *PRTestTestSuite) git(dir string, args ...string) {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	s.Require().NoError(err, string(out))
}

func (s *PRTestTestSuite) registry(test config.RepoTest) config.Registry {
	r := testRegistry()
	r.Projects[0].Repos[0].Test = test
	return r
}

// appTest starts by writing started into the checkout, and stops by adding a line to stops.log of the workspace.
func (s *PRTestTestSuite) appTest() config.RepoTest {
	return config.RepoTest{
		Start: "echo up > started",
		Stop:  fmt.Sprintf("pwd >> %s", filepath.Join(s.workspace, "stops.log")),
		URL:   s.app.URL,
	}
}

func (s *PRTestTestSuite) newTester(registry config.Registry) *usecase.PRTest {
	return s.newTesterIn("acme", registry)
}

// newTesterIn is the tester of the service of a workspace; every tester of a suite shares the device slot. The test
// ends only after its started tests finish, so a failed start that still stops its checkout cannot race the removal of
// the temp folders.
func (s *PRTestTestSuite) newTesterIn(workspace string, registry config.Registry) *usecase.PRTest {
	tester := usecase.NewPRTest(s.testerData(workspace, registry))
	s.T().Cleanup(tester.Wait)
	return tester
}

func (s *PRTestTestSuite) testerData(workspace string, registry config.Registry) usecase.PRTestData {
	return usecase.PRTestData{
		Workspace:       workspace,
		WorkspaceFolder: s.workspace,
		Registry:        registry,
		RepoPath:        func(repo string) string { return filepath.Join(s.workspace, repo) },
		Git:             git.New(),
		Shell:           shell.New(),
		Slots:           testslot.New(s.slots),
		Priority:        s.priority,
		Slack:           slackpost.NewPoster(s.slack.API()),
		OwnerID:         statusOwnerID,
		TestPages:       usecase.NewTestPages(testPageBase, registry),
		Runs:            s.runs,
		HTTP:            &http.Client{Timeout: time.Second},
		FreeMemory:      func() (uint64, error) { return s.free, nil },
		Background:      s.Ctx,
		Timeout:         time.Minute,
		PollInterval:    10 * time.Millisecond,
		Sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
		Now: s.Clock.Now,
	}
}

func (s *PRTestTestSuite) click(t *usecase.PRTest) {
	s.Require().NoError(t.Test(s.Ctx, controllerslack.TestClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}))
}

// settled polls the test state until it is ready or failed.
func (s *PRTestTestSuite) settled(t *usecase.PRTest) usecase.TestState {
	var state usecase.TestState
	s.Require().Eventually(func() bool {
		var ok bool
		state, ok = t.State(statusRunKey, prRepo)
		return ok && state.Phase != usecase.TestStarting
	}, 10*time.Second, 10*time.Millisecond)
	return state
}

func (s *PRTestTestSuite) checkout() string {
	return filepath.Join(s.workspace, ".autopilot-tests", prRepo+"-test")
}

func (s *PRTestTestSuite) TestTest_StartsThePRHeadAndIsReadyWhenTheAppAnswers() {
	tester := s.newTester(s.registry(s.appTest()))

	s.click(tester)

	s.Equal(usecase.TestState{Phase: usecase.TestReady, Detail: "the app answers", URL: s.app.URL}, s.settled(tester))
	head, err := os.ReadFile(filepath.Join(s.checkout(), prHeadFile))
	s.Require().NoError(err)
	s.Equal(prHeadContent, string(head))
	s.FileExists(filepath.Join(s.checkout(), "started"))
}

func (s *PRTestTestSuite) controlTester(registry config.Registry, state string) *usecase.PRTest {
	dir := s.T().TempDir()
	s.T().Setenv("FAKE_GH_DIR", dir)
	s.Require().NoError(os.WriteFile(filepath.Join(dir, "view-7.json"), []byte(fmt.Sprintf(`{"state":%q}`, state)), 0o600))
	bin, err := filepath.Abs(filepath.Join("testdata", "fake-gh.sh"))
	s.Require().NoError(err)
	d := s.testerData("acme", registry)
	d.GH = gh.New(bin, time.Second)
	return usecase.NewPRTest(d)
}

func (s *PRTestTestSuite) TestControlPreviewStartsRegisteredUnmergedPRHead() {
	tester := s.controlTester(s.registry(s.appTest()), "OPEN")
	defer tester.Wait()
	control := new(CLISuite)
	control.SetT(s.T())
	control.SetupTest()
	defer control.TearDownTest()
	mux := socket.NewMux()
	mux.Register(socket.VerbPRTest, socket.NewPRTestHandler(tester))
	mux.Register(socket.VerbTestStop, socket.NewTestStopHandler(tester))
	control.start(mux)

	code, out, errOut := control.viaEnv("pr-test", string(statusRunKey), "--repo", prRepo)

	s.Require().Equal(0, code, errOut)
	s.Contains(out, "PR preview")
	s.Contains(out, prURL)
	s.Equal(usecase.TestReady, s.settled(tester).Phase)
	head, err := os.ReadFile(filepath.Join(s.checkout(), prHeadFile))
	s.Require().NoError(err)
	s.Equal(prHeadContent, string(head))
	s.FileExists(filepath.Join(s.checkout(), "started"))
	slot, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	s.Equal(statusRunKey, slot.IssueKey)
	s.Equal(prRepo, slot.Repo)
	s.NotEmpty(slot.SHA, "a document review must bind to the exact service-owned preview head")
	tester.Wait()
	code, out, errOut = control.viaEnv("test-stop")
	s.Equal(0, code, errOut)
	s.Contains(out, "stopped")
	_, held, err = testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.False(held)
}

func (s *PRTestTestSuite) TestControlPreviewRefusesUnauthorizedOrClosedTargets() {
	for _, invalid := range []string{"unknown run", "ended run", "unknown repo", "unserved project", "unregistered PR", "wrong PR repo", "disabled test", "merged watch", "MERGED", "CLOSED", "GH error", "no GH reader"} {
		s.Run(invalid, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			req := socket.Request{Key: string(statusRunKey), Repo: prRepo}
			state := "OPEN"
			switch invalid {
			case "unknown run":
				req.Key = "ACM-404"
			case "ended run":
				child.Require().NoError(child.runs.End(child.Ctx, statusRunKey, child.Clock.Now()))
			case "unknown repo":
				req.Repo = "other"
			case "unserved project":
				registry.Projects = nil
			case "unregistered PR":
				child.Require().NoError(child.runs.SetPR(child.Ctx, statusRunKey, prRepo, "", child.Clock.Now()))
			case "wrong PR repo":
				child.Require().NoError(child.runs.SetPR(child.Ctx, statusRunKey, prRepo, "https://github.com/acme/other/pull/7", child.Clock.Now()))
			case "disabled test":
				registry.Projects[0].Repos[0].Test = config.RepoTest{}
			case "merged watch":
				child.Require().NoError(child.runs.SetPRWatch(child.Ctx, statusRunKey, prRepo, domain.PRWatch{State: "merged"}, child.Clock.Now()))
			case "MERGED", "CLOSED":
				state = invalid
			}
			tester := child.controlTester(registry, state)
			if invalid == "no GH reader" {
				tester = child.newTester(registry)
			}
			defer tester.Wait()
			if invalid == "GH error" {
				child.Require().NoError(os.WriteFile(filepath.Join(os.Getenv("FAKE_GH_DIR"), "view-fails"), []byte("fail"), 0o600))
			}

			resp := socket.NewPRTestHandler(tester)(child.Ctx, req)

			child.Equal(socket.CodeError, resp.Code, resp.Output)
			_, held, err := testslot.New(child.slots).Current()
			child.Require().NoError(err)
			child.False(held)
			child.NoFileExists(filepath.Join(child.checkout(), "started"))
			child.NoFileExists(filepath.Join(child.workspace, "stops.log"))
		})
	}
}

func (s *PRTestTestSuite) TestControlPreviewBusyDoesNotReplaceTheOwnersTest() {
	registry := s.registry(s.appTest())
	tester := s.controlTester(registry, "OPEN")
	s.True(s.testMain(tester, registry))
	tester.Wait()

	resp := socket.NewPRTestHandler(tester)(s.Ctx, socket.Request{Key: string(statusRunKey), Repo: prRepo})

	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "under test")
	slot, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	s.Empty(slot.IssueKey)
	s.Equal(mainThreadTS, slot.ThreadTS)
	s.NoFileExists(filepath.Join(s.workspace, "stops.log"))
}

func (s *PRTestTestSuite) TestControlTestStopFreesRestoredSlotBeforeRestartAndIsIdempotent() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.True(s.testMain(tester, registry))
	tester.Wait()
	restarted := false
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: socket.NewSteps(), Tests: testslot.New(s.slots), Messages: new(unanswered), Workspace: "acme", Limit: time.Second,
		Restart: func() { restarted = true },
	})
	s.Equal(socket.CodeError, restart(s.Ctx, socket.Request{}).Code)
	s.False(restarted)

	stop := socket.NewTestStopHandler(s.newTester(registry))
	resp := stop(s.Ctx, socket.Request{})

	s.Require().Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Contains(resp.Output, "stopped")
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.False(held)
	s.Equal(socket.CodeOK, restart(s.Ctx, socket.Request{}).Code)
	s.True(restarted)
	resp = stop(s.Ctx, socket.Request{})
	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Contains(resp.Output, "no test")
	stops, err := os.ReadFile(filepath.Join(s.workspace, "stops.log"))
	s.Require().NoError(err)
	s.Equal(1, strings.Count(string(stops), "\n"))
}

func (s *PRTestTestSuite) TestControlTestStopFailureKeepsSlotAndRestartGuard() {
	test := s.appTest()
	test.Stop = "exit 1"
	registry := s.registry(test)
	tester := s.newTester(registry)
	s.True(s.testMain(tester, registry))
	tester.Wait()

	resp := socket.NewTestStopHandler(tester)(s.Ctx, socket.Request{})

	s.Equal(socket.CodeError, resp.Code)
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: socket.NewSteps(), Tests: testslot.New(s.slots), Messages: new(unanswered), Workspace: "acme", Limit: time.Second,
		Restart: func() { s.Fail("a failed stop cannot permit a restart") },
	})
	s.Equal(socket.CodeError, restart(s.Ctx, socket.Request{}).Code)
}

func (s *PRTestTestSuite) TestFailedStartWithFailedStopKeepsSlotAndRestartProtection() {
	test := s.appTest()
	test.Start = "exit 1"
	test.Stop = "exit 1"
	tester := s.newTester(s.registry(test))
	s.click(tester)
	tester.Wait()

	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held, "a failed stop must retain the test's device reservation")
	restart := socket.NewRestartHandler(socket.RestartData{
		Steps: socket.NewSteps(), Tests: testslot.New(s.slots), Messages: new(unanswered), Workspace: "acme", Limit: time.Second,
		Restart: func() { s.Fail("a failed cleanup must not permit a restart") },
	})
	s.Equal(socket.CodeError, restart(s.Ctx, socket.Request{}).Code)
}

func (s *PRTestTestSuite) TestTest_CleansUpOldBuildsBeforeTheStart() {
	data := s.testerData("acme", s.registry(config.RepoTest{
		Start: fmt.Sprintf("echo start >> %s", filepath.Join(s.workspace, "steps.log")),
		Stop:  "true",
		URL:   s.app.URL,
	}))
	data.Cleanup = fmt.Sprintf("echo cleanup >> %s", filepath.Join(s.workspace, "steps.log"))
	tester := usecase.NewPRTest(data)

	s.click(tester)

	s.Equal(usecase.TestReady, s.settled(tester).Phase)
	steps, err := os.ReadFile(filepath.Join(s.workspace, "steps.log"))
	s.Require().NoError(err)
	s.Equal("cleanup\nstart\n", string(steps))
}

func (s *PRTestTestSuite) TestTest_WaitsOnTheCheckURLAndShowsTheBrowserURL() {
	const browserURL = "http://127.0.0.1:1"
	test := s.appTest()
	test.URL = browserURL
	test.CheckURL = s.app.URL
	tester := s.newTester(s.registry(test))

	s.click(tester)

	s.Equal(usecase.TestState{Phase: usecase.TestReady, Detail: "the app answers", URL: browserURL}, s.settled(tester))
}

func (s *PRTestTestSuite) TestTest_ClickWhileAnotherServiceTestsIsANoticeAndStartsNothing() {
	registry := s.registry(s.appTest())
	other := s.newTesterIn("other", registry)
	s.click(other)
	s.Equal(usecase.TestReady, s.settled(other).Phase)
	s.Require().NoError(os.Remove(filepath.Join(s.checkout(), "started")))
	tester := s.newTesterIn("acme", registry)

	s.click(tester)

	state, ok := tester.State(statusRunKey, prRepo)
	s.True(ok)
	s.Equal(usecase.TestBusy, state.Phase)
	s.Contains(s.lastPost(), "Did not start the test of "+prRepo)
	s.NoFileExists(filepath.Join(s.checkout(), "started"))
}

func (s *PRTestTestSuite) TestTest_ClickOnTheRunningTestIsANoticeAndKeepsItReady() {
	tester := s.newTester(s.registry(s.appTest()))
	s.click(tester)
	s.settled(tester)

	s.click(tester)

	state, _ := tester.State(statusRunKey, prRepo)
	s.Equal(usecase.TestReady, state.Phase)
	s.Contains(s.lastPost(), "The test of "+prRepo+" already runs")
	_, err := os.Stat(filepath.Join(s.workspace, "stops.log"))
	s.True(os.IsNotExist(err))
}

func (s *PRTestTestSuite) TestTest_ReadyTestTurnsTheTestButtonOfTheCardIntoOpenAppAndStopTest() {
	tester := s.newTester(s.registry(s.appTest()))

	s.click(tester)
	s.settled(tester)

	card := s.eventuallyCard(func(blocks string) bool { return strings.Contains(blocks, `"action_id":"`+slackpost.StopTestAction+`"`) })
	s.Contains(card.Blocks, `"url":"`+s.app.URL+`"`)
	s.NotContains(card.Blocks, `"action_id":"`+slackpost.TestAction+`"`)
	s.Empty(s.slack.Posts())
}

func (s *PRTestTestSuite) TestStop_RunsTheStopInTheCheckoutAndFreesTheSlot() {
	tester := s.newTester(s.registry(s.appTest()))
	s.click(tester)
	s.settled(tester)

	stopped, err := tester.Stop(s.Ctx, statusRunKey, prRepo)

	s.Require().NoError(err)
	s.True(stopped)
	stops, err := os.ReadFile(filepath.Join(s.workspace, "stops.log"))
	s.Require().NoError(err)
	want, err := filepath.EvalSymlinks(s.checkout())
	s.Require().NoError(err)
	s.Require().Equal(1, strings.Count(string(stops), "\n"))
	actual, err := filepath.EvalSymlinks(strings.TrimSuffix(string(stops), "\n"))
	s.Require().NoError(err)
	s.Equal(want, actual)
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.False(held)
	state, _ := tester.State(statusRunKey, prRepo)
	s.Equal(usecase.TestStopped, state.Phase)
}

func (s *PRTestTestSuite) TestStop_TestOfAnotherWorkspaceIsNotStopped() {
	registry := s.registry(s.appTest())
	other := s.newTesterIn("other", registry)
	s.click(other)
	s.settled(other)

	stopped, err := s.newTesterIn("acme", registry).Stop(s.Ctx, statusRunKey, prRepo)

	s.Require().NoError(err)
	s.False(stopped)
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
}

func (s *PRTestTestSuite) TestStopClick_GivesTheCardItsTestButtonBackAndPostsNothing() {
	tester := s.newTester(s.registry(s.appTest()))
	s.click(tester)
	s.settled(tester)
	s.eventuallyCard(func(blocks string) bool { return strings.Contains(blocks, `"action_id":"`+slackpost.StopTestAction+`"`) })

	s.Require().NoError(tester.StopClick(s.Ctx, controllerslack.StopTestClick{IssueKey: string(statusRunKey), Repo: prRepo, ChannelID: statusChannelID}))

	updates := s.slack.Updates()
	last := updates[len(updates)-1]
	s.Equal(prCardTS, last.TS)
	s.Contains(last.Blocks, `"action_id":"`+slackpost.TestAction+`"`)
	s.NotContains(last.Blocks, `"action_id":"`+slackpost.StopTestAction+`"`)
	s.Empty(s.slack.Posts())
}

func (s *PRTestTestSuite) TestTest_FailedStartIsShownAndToldInTheThreadWithTheLog() {
	test := s.appTest()
	test.Start = "echo broken build; exit 3"
	tester := s.newTester(s.registry(test))

	s.click(tester)

	state := s.settled(tester)
	s.Equal(usecase.TestFailed, state.Phase)
	logPath := s.checkout() + ".log"
	s.Contains(state.Detail, logPath)
	logged, err := os.ReadFile(logPath)
	s.Require().NoError(err)
	s.Contains(string(logged), "broken build")
	s.Require().Eventually(func() bool {
		return strings.Contains(s.lastPost(), "Test of "+prRepo+" failed") && strings.Contains(s.lastPost(), logPath)
	}, 5*time.Second, 10*time.Millisecond)
	s.Require().Eventually(func() bool {
		_, held, err := testslot.New(s.slots).Current()
		return err == nil && !held
	}, 5*time.Second, 10*time.Millisecond)
}

func (s *PRTestTestSuite) TestTest_StartFreezesTheRunsAndUsesTheMemoryTheyFree() {
	s.free = 1 << 30
	s.priority.freeze = func() { s.free = plenty }
	tester := s.newTester(s.registry(s.appTest()))

	s.click(tester)

	s.Equal(usecase.TestReady, s.settled(tester).Phase)
	s.Equal(1, s.priority.Calls())
}

// fails when a failed test shows as failed while its app is still being stopped.
func (s *PRTestTestSuite) TestTest_AFailedTestShowsFailedOnlyAfterItsAppStopped() {
	stops := filepath.Join(s.workspace, "stops.log")
	test := s.appTest()
	test.Start = "exit 3"
	test.Stop = fmt.Sprintf("sleep 0.3; pwd >> %s", stops)
	tester := s.newTester(s.registry(test))

	s.click(tester)

	s.Equal(usecase.TestFailed, s.settled(tester).Phase)
	s.FileExists(stops)
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.False(held)
}

func (s *PRTestTestSuite) TestTest_LowMemoryRefusesTheStart() {
	s.free = 1 << 30
	tester := s.newTester(s.registry(s.appTest()))

	s.click(tester)

	state := s.settled(tester)
	s.Equal(usecase.TestFailed, state.Phase)
	s.Contains(state.Detail, "1024 MiB of memory is free")
	s.NoFileExists(filepath.Join(s.checkout(), "started"))
	// the failed phase shows before the stop commands end in the workspace; the thread line comes after them
	s.Require().Eventually(func() bool {
		return strings.Contains(s.lastPost(), "The test of "+prRepo+" could not start yet")
	}, 5*time.Second, 10*time.Millisecond)
}

func (s *PRTestTestSuite) TestTest_ClickOfARepoWithoutATestIsIgnored() {
	tester := s.newTester(testRegistry())

	s.click(tester)

	_, ok := tester.State(statusRunKey, prRepo)
	s.False(ok)
	s.NoDirExists(s.checkout())
}

func (s *PRTestTestSuite) TestTest_ClickFromAnotherChannelIsIgnored() {
	tester := s.newTester(s.registry(s.appTest()))

	s.Require().NoError(tester.Test(s.Ctx, controllerslack.TestClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: "C-OTHER"}))

	_, ok := tester.State(statusRunKey, prRepo)
	s.False(ok)
}

func (s *PRTestTestSuite) lastPost() string {
	posts := s.slack.Posts()
	if len(posts) == 0 {
		return ""
	}
	return posts[len(posts)-1].Text
}

func (s *PRTestTestSuite) TestTest_ShowsTheTunnelURLOfTheAppInPlaceOfItsURL() {
	const tunnelURL = "https://brave-fox-12.trycloudflare.com"
	d := s.testerData("acme", s.registry(s.appTest()))
	d.AppURLs = usecase.StaticURLs{prRepo: tunnelURL}
	tester := usecase.NewPRTest(d)

	s.click(tester)

	s.Equal(usecase.TestState{Phase: usecase.TestReady, Detail: "the app answers", URL: tunnelURL}, s.settled(tester))
	card := s.eventuallyCard(func(blocks string) bool { return strings.Contains(blocks, `"action_id":"`+slackpost.StopTestAction+`"`) })
	s.Contains(card.Blocks, `"url":"`+tunnelURL+`"`)
}

// eventuallyCard waits until the PR card is redrawn with blocks that match, and returns that redraw.
func (s *PRTestTestSuite) eventuallyCard(match func(blocks string) bool) SlackPost {
	var card SlackPost
	s.Require().Eventually(func() bool {
		for _, u := range s.slack.Updates() {
			if u.TS == prCardTS && match(u.Blocks) {
				card = u
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	return card
}

const mainThreadTS = "1700002000.000100"

func (s *PRTestTestSuite) testMain(t *usecase.PRTest, registry config.Registry) bool {
	started, err := t.TestMain(s.Ctx, usecase.MainTest{ChannelID: statusChannelID, ThreadTS: mainThreadTS, Repo: registry.Projects[0].Repos[0]})
	s.Require().NoError(err)
	return started
}

// eventuallyTestCard waits for the card of the default branch test in its thread and its persisted slot record.
func (s *PRTestTestSuite) eventuallyTestCard() SlackPost {
	var card SlackPost
	s.Require().Eventually(func() bool {
		for _, p := range s.slack.Posts() {
			if p.ThreadTS == mainThreadTS && strings.Contains(p.Blocks, `"action_id":"`+slackpost.StopMainTestAction+`"`) {
				slot, held, err := testslot.New(s.slots).Current()
				if err == nil && held && slot.CardTS == p.TS {
					card = p
					return true
				}
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	return card
}

func (s *PRTestTestSuite) TestTestMain_StartsTheDefaultBranchAndPostsTheAppWithStopTestInTheThread() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)

	s.True(s.testMain(tester, registry))

	card := s.eventuallyTestCard()
	s.Contains(card.Text, "on main")
	s.Contains(card.Blocks, `"url":"`+s.app.URL+`"`)
	s.Contains(card.Blocks, mainThreadTS+" "+prRepo)
	s.FileExists(filepath.Join(s.checkout(), "started"))
	s.NoFileExists(filepath.Join(s.checkout(), prHeadFile))
}

func (s *PRTestTestSuite) TestStopMain_RunsTheStopFreesTheSlotAndMarksTheCard() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.testMain(tester, registry)
	card := s.eventuallyTestCard()

	stopped, err := tester.StopMain(s.Ctx, statusChannelID, mainThreadTS, prRepo)

	s.Require().NoError(err)
	s.True(stopped)
	s.FileExists(filepath.Join(s.workspace, "stops.log"))
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.False(held)
	updates := s.slack.Updates()
	s.Require().NotEmpty(updates)
	last := updates[len(updates)-1]
	s.Equal(card.TS, last.TS)
	s.Contains(last.Blocks, "Stopped the test of "+prRepo)
	s.NotContains(last.Blocks, slackpost.StopMainTestAction)
}

func (s *PRTestTestSuite) TestStopMainClick_AfterARestartStopsTheTestAndClosesTheClickedCard() {
	registry := s.registry(s.appTest())
	s.testMain(s.newTester(registry), registry)
	card := s.eventuallyTestCard()
	posts := len(s.slack.Posts())

	s.Require().NoError(s.newTester(registry).StopMainClick(s.Ctx, controllerslack.StopMainTestClick{
		ThreadTS: mainThreadTS, Repo: prRepo, ChannelID: statusChannelID, MessageTS: card.TS, CardText: card.Text}))

	s.FileExists(filepath.Join(s.workspace, "stops.log"))
	updates := s.slack.Updates()
	s.Require().NotEmpty(updates)
	last := updates[len(updates)-1]
	s.Equal(card.TS, last.TS)
	s.Contains(last.Blocks, "Stopped the test of "+prRepo)
	s.NotContains(last.Blocks, slackpost.StopMainTestAction)
	s.Len(s.slack.Posts(), posts)
}

func (s *PRTestTestSuite) TestStopMainClick_OnATestThatDoesNotRunClosesTheClickedCardAndPostsNothing() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.testMain(tester, registry)
	card := s.eventuallyTestCard()
	_, err := tester.StopMain(s.Ctx, statusChannelID, mainThreadTS, prRepo)
	s.Require().NoError(err)
	posts := len(s.slack.Posts())

	s.Require().NoError(tester.StopMainClick(s.Ctx, controllerslack.StopMainTestClick{
		ThreadTS: mainThreadTS, Repo: prRepo, ChannelID: statusChannelID, MessageTS: card.TS, CardText: card.Text}))

	updates := s.slack.Updates()
	last := updates[len(updates)-1]
	s.Equal(card.TS, last.TS)
	s.Contains(last.Blocks, "The test of "+prRepo+" is stopped.")
	s.NotContains(last.Blocks, slackpost.StopMainTestAction)
	s.Len(s.slack.Posts(), posts)
}

func (s *PRTestTestSuite) TestStopClick_OnATestThatDoesNotRunGivesTheCardItsTestButtonAndPostsNothing() {
	tester := s.newTester(s.registry(s.appTest()))

	s.Require().NoError(tester.StopClick(s.Ctx, controllerslack.StopTestClick{IssueKey: string(statusRunKey), Repo: prRepo, ChannelID: statusChannelID}))

	card := s.eventuallyCard(func(blocks string) bool { return strings.Contains(blocks, `"action_id":"`+slackpost.TestAction+`"`) })
	s.NotContains(card.Blocks, slackpost.StopTestAction)
	s.Empty(s.slack.Posts())
}

func (s *PRTestTestSuite) TestStopMain_OtherThreadStopsNothing() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.testMain(tester, registry)
	s.eventuallyTestCard()

	stopped, err := tester.StopMain(s.Ctx, statusChannelID, "1700009999.000100", prRepo)

	s.Require().NoError(err)
	s.False(stopped)
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
}

func (s *PRTestTestSuite) TestTestMain_WhileAPRTestRunsIsANoticeAndStartsNothing() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.click(tester)
	s.settled(tester)

	s.False(s.testMain(tester, registry))

	s.Contains(s.lastPost(), "Did not start the test of "+prRepo+": "+prRepo+" of "+string(statusRunKey)+" is under test")
}

func (s *PRTestTestSuite) TestTest_PRClickWhileADefaultBranchTestRunsNamesIt() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.testMain(tester, registry)
	s.eventuallyTestCard()

	s.click(tester)

	s.Contains(s.lastPost(), prRepo+" on its default branch is under test")
}

func (s *PRTestTestSuite) TestTest_ClickWhileAnotherTestRunsOffersToReplaceIt() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.testMain(tester, registry)
	s.eventuallyTestCard()

	s.click(tester)

	posts := s.slack.Posts()
	busy := posts[len(posts)-1]
	s.Contains(busy.Blocks, `"action_id":"`+slackpost.ReplaceTestAction+`"`)
	s.Contains(busy.Blocks, string(statusRunKey)+" "+prURL)
}

func (s *PRTestTestSuite) TestTestMain_WhileAnotherTestRunsOffersToReplaceIt() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.click(tester)
	s.settled(tester)

	s.False(s.testMain(tester, registry))

	posts := s.slack.Posts()
	busy := posts[len(posts)-1]
	s.Equal(mainThreadTS, busy.ThreadTS)
	s.Contains(busy.Blocks, `"action_id":"`+slackpost.ReplaceMainTestAction+`"`)
	s.Contains(busy.Blocks, mainThreadTS+" "+prRepo)
}

func (s *PRTestTestSuite) TestTestMain_WhileTheSameAppIsUnderTestShowsItsCardAgainInTheNewThread() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.testMain(tester, registry)
	s.eventuallyTestCard()
	const againTS = "1700002999.000100"

	started, err := tester.TestMain(s.Ctx, usecase.MainTest{ChannelID: statusChannelID, ThreadTS: againTS, Repo: registry.Projects[0].Repos[0]})

	s.Require().NoError(err)
	s.False(started, "the running test goes on, no second test starts")
	posts := s.slack.Posts()
	again := posts[len(posts)-1]
	s.Equal(againTS, again.ThreadTS)
	s.Contains(again.Text, "already")
	s.Contains(again.Blocks, `"url":"`+s.app.URL+`"`)
	s.Contains(again.Blocks, `"action_id":"`+slackpost.StopMainTestAction+`"`)
	s.Contains(again.Blocks, mainThreadTS+" "+prRepo, "Stop test stops the running test")
	s.NotContains(again.Blocks, slackpost.ReplaceMainTestAction)
}

func (s *PRTestTestSuite) TestReplaceClick_StopsTheDefaultBranchTestAndStartsThePRTest() {
	registry := s.registry(s.appTest())
	tester := s.newTester(registry)
	s.testMain(tester, registry)
	card := s.eventuallyTestCard()
	tester.Wait()

	s.Require().NoError(tester.ReplaceClick(s.Ctx, controllerslack.TestClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}))

	s.Equal(usecase.TestReady, s.settled(tester).Phase)
	s.FileExists(filepath.Join(s.workspace, "stops.log"))
	slot, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	s.Equal(statusRunKey, slot.IssueKey)
	updates := s.slack.Updates()
	s.True(slices.ContainsFunc(updates, func(u SlackPost) bool {
		return u.TS == card.TS && strings.Contains(u.Blocks, "Stopped the test of "+prRepo)
	}))
}

func (s *PRTestTestSuite) TestReplaceClick_StopsTheTestOfAnotherServiceAndStartsThisOne() {
	registry := s.registry(s.appTest())
	other := s.newTesterIn("other", registry)
	s.click(other)
	s.Equal(usecase.TestReady, s.settled(other).Phase)
	tester := s.newTesterIn("acme", registry)

	s.Require().NoError(tester.ReplaceClick(s.Ctx, controllerslack.TestClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}))

	s.Equal(usecase.TestReady, s.settled(tester).Phase)
	s.FileExists(filepath.Join(s.workspace, "stops.log"))
	slot, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	s.Equal("acme", slot.Workspace)
}

func (s *PRTestTestSuite) TestReplaceClick_OnTheRunningTestKeepsIt() {
	tester := s.newTester(s.registry(s.appTest()))
	s.click(tester)
	s.settled(tester)

	s.Require().NoError(tester.ReplaceClick(s.Ctx, controllerslack.TestClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}))

	state, _ := tester.State(statusRunKey, prRepo)
	s.Equal(usecase.TestReady, state.Phase)
	s.NoFileExists(filepath.Join(s.workspace, "stops.log"))
}

// restartedTester is the tester of a new service of the same workspace, whose test app has a new tunnel address.
func (s *PRTestTestSuite) restartedTester(registry config.Registry, appURL string) *usecase.PRTest {
	d := s.testerData("acme", registry)
	d.AppURLs = usecase.StaticURLs{prRepo: appURL}
	return usecase.NewPRTest(d)
}

func (s *PRTestTestSuite) channels(registry config.Registry) map[string]config.Project {
	return map[string]config.Project{statusChannelID: registry.Projects[0]}
}

func (s *PRTestTestSuite) TestResume_RedrawsTheDefaultBranchTestCardWithTheNewAppAddress() {
	const newURL = "https://new-address.trycloudflare.com"
	registry := s.registry(s.appTest())
	s.testMain(s.newTester(registry), registry)
	card := s.eventuallyTestCard()
	// the slot stores the card after it is posted; a resume before that posts a new card
	s.Require().Eventually(func() bool {
		slot, _, err := testslot.New(s.slots).Current()
		return err == nil && slot.CardTS == card.TS
	}, 5*time.Second, 10*time.Millisecond)
	tester := s.restartedTester(registry, newURL)

	tester.Resume(s.Ctx, s.channels(registry))

	updates := s.slack.Updates()
	s.Require().NotEmpty(updates)
	last := updates[len(updates)-1]
	s.Equal(card.TS, last.TS)
	s.Contains(last.Blocks, `"url":"`+newURL+`"`)
	s.Contains(last.Blocks, slackpost.StopMainTestAction)
	stopped, err := tester.StopMain(s.Ctx, statusChannelID, mainThreadTS, prRepo)
	s.Require().NoError(err)
	s.True(stopped)
	updates = s.slack.Updates()
	s.Contains(updates[len(updates)-1].Blocks, "Stopped the test of "+prRepo)
}

// markedApp is a test whose app answers only while its marker file exists: the start makes the file, the stop and
// kill remove it.
func (s *PRTestTestSuite) markedApp() (test config.RepoTest, kill func()) {
	marker := filepath.Join(s.workspace, "app-up")
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := os.Stat(marker); err != nil {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	s.T().Cleanup(app.Close)
	return config.RepoTest{Start: "touch " + marker, Stop: "rm -f " + marker, URL: app.URL},
		func() { s.Require().NoError(os.Remove(marker)) }
}

// storedCard waits until the slot holds a posted card, and returns the slot.
func (s *PRTestTestSuite) storedCard() domain.TestSlot {
	var slot domain.TestSlot
	s.Require().Eventually(func() bool {
		current, ok, err := testslot.New(s.slots).Current()
		slot = current
		return err == nil && ok && current.CardTS != ""
	}, 5*time.Second, 10*time.Millisecond)
	return slot
}

func (s *PRTestTestSuite) lastUpdate(ts string) SlackPost {
	updates := slices.Clone(s.slack.Updates())
	slices.Reverse(updates)
	i := slices.IndexFunc(updates, func(u SlackPost) bool { return u.TS == ts })
	s.Require().GreaterOrEqual(i, 0, "no update of the card %s", ts)
	return updates[i]
}

func (s *PRTestTestSuite) TestResume_StartsADefaultBranchTestAgainWhenItsAppIsDead() {
	test, kill := s.markedApp()
	registry := s.registry(test)
	s.testMain(s.newTester(registry), registry)
	old := s.storedCard()
	kill()

	s.newTester(registry).Resume(s.Ctx, s.channels(registry))

	var slot domain.TestSlot
	s.Require().Eventually(func() bool {
		slot = s.storedCard()
		return slot.CardTS != old.CardTS
	}, 5*time.Second, 10*time.Millisecond)
	s.Equal(mainThreadTS, slot.ThreadTS)
	s.FileExists(filepath.Join(s.workspace, "app-up"))
	s.NotContains(s.lastUpdate(old.CardTS).Blocks, "open-test-app", "the old card opens nothing")
}

func (s *PRTestTestSuite) TestResume_StartsAPRTestAgainWhenItsAppIsDead() {
	test, kill := s.markedApp()
	registry := s.registry(test)
	first := s.newTester(registry)
	s.click(first)
	s.Require().Equal(usecase.TestReady, s.settled(first).Phase)
	first.Wait()
	kill()
	tester := s.newTester(registry)

	tester.Resume(s.Ctx, s.channels(registry))

	s.Equal(usecase.TestReady, s.settled(tester).Phase)
	s.FileExists(filepath.Join(s.workspace, "app-up"))
}

func (s *PRTestTestSuite) TestTestMain_WhileTheSameAppIsUnderTestButDeadStartsItInTheNewThread() {
	test, kill := s.markedApp()
	registry := s.registry(test)
	tester := s.newTester(registry)
	s.testMain(tester, registry)
	old := s.storedCard()
	tester.Wait()
	kill()
	const againTS = "1700002999.000100"

	started, err := tester.TestMain(s.Ctx, usecase.MainTest{ChannelID: statusChannelID, ThreadTS: againTS, Repo: registry.Projects[0].Repos[0]})

	s.Require().NoError(err)
	s.True(started)
	slot := s.storedCard()
	s.Equal(againTS, slot.ThreadTS)
	s.FileExists(filepath.Join(s.workspace, "app-up"))
	s.NotContains(s.lastUpdate(old.CardTS).Blocks, "open-test-app", "the old card opens nothing")
}

func (s *PRTestTestSuite) TestResume_RedrawsTheRepeatedCardWithTheNewAppAddressAndStopClosesIt() {
	const newURL = "https://new-address.trycloudflare.com"
	const againTS = "1700002999.000100"
	registry := s.registry(s.appTest())
	first := s.newTester(registry)
	s.testMain(first, registry)
	s.storedCard()
	first.Wait()
	_, err := first.TestMain(s.Ctx, usecase.MainTest{ChannelID: statusChannelID, ThreadTS: againTS, Repo: registry.Projects[0].Repos[0]})
	s.Require().NoError(err)
	posts := s.slack.Posts()
	again := posts[len(posts)-1]
	s.Require().Equal(againTS, again.ThreadTS)
	tester := s.restartedTester(registry, newURL)

	tester.Resume(s.Ctx, s.channels(registry))

	card := s.lastUpdate(again.TS)
	s.Contains(card.Blocks, `"url":"`+newURL+`"`)
	s.Contains(card.Blocks, mainThreadTS+" "+prRepo, "Stop test stops the running test")
	stopped, err := tester.StopMain(s.Ctx, statusChannelID, mainThreadTS, prRepo)
	s.Require().NoError(err)
	s.True(stopped)
	s.NotContains(s.lastUpdate(again.TS).Blocks, "open-test-app")
}

// lateURLs knows no address until Await returns, as a tunnel that opens after the service started.
type lateURLs struct {
	mu   sync.Mutex
	url  string
	open bool
}

func (u *lateURLs) Get(string) (string, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.url, u.open
}

func (u *lateURLs) Await(context.Context, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.open = true
}

func (s *PRTestTestSuite) TestResume_ShowsTheTunnelThatOpensAfterTheServiceStarted() {
	const newURL = "https://new-address.trycloudflare.com"
	registry := s.registry(s.appTest())
	first := s.newTester(registry)
	s.testMain(first, registry)
	old := s.storedCard()
	first.Wait()
	d := s.testerData("acme", registry)
	d.AppURLs = &lateURLs{url: newURL}

	usecase.NewPRTest(d).Resume(s.Ctx, s.channels(registry))

	s.Contains(s.lastUpdate(old.CardTS).Blocks, `"url":"`+newURL+`"`)
}

func (s *PRTestTestSuite) TestResume_PostsANewCardForADefaultBranchTestWithAnUnknownCard() {
	const newURL = "https://new-address.trycloudflare.com"
	registry := s.registry(s.appTest())
	_, claimed, err := testslot.New(s.slots).Claim(domain.TestSlot{Workspace: "acme", Repo: prRepo, ThreadTS: mainThreadTS,
		Dir: s.checkout(), Stop: s.appTest().Stop, At: s.Clock.Now()})
	s.Require().NoError(err)
	s.Require().True(claimed)

	s.restartedTester(registry, newURL).Resume(s.Ctx, s.channels(registry))

	card := s.eventuallyTestCard()
	s.Equal(statusChannelID, card.Channel)
	s.Contains(card.Blocks, `"url":"`+newURL+`"`)
	slot, _, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.Equal(card.TS, slot.CardTS)
}

func (s *PRTestTestSuite) TestResume_RedrawsThePRCardWithTheNewAppAddress() {
	const newURL = "https://new-address.trycloudflare.com"
	registry := s.registry(s.appTest())
	first := s.newTester(registry)
	s.click(first)
	s.settled(first)
	tester := s.restartedTester(registry, newURL)

	tester.Resume(s.Ctx, s.channels(registry))

	card := s.eventuallyCard(func(blocks string) bool { return strings.Contains(blocks, `"url":"`+newURL+`"`) })
	s.Contains(card.Blocks, slackpost.StopTestAction)
	state, ok := tester.State(statusRunKey, prRepo)
	s.True(ok)
	s.Equal(usecase.TestState{Phase: usecase.TestReady, Detail: "the app answers", URL: newURL}, state)
}

func (s *PRTestTestSuite) TestResume_LeavesTheTestOfAnotherServiceAlone() {
	registry := s.registry(s.appTest())
	other := s.newTesterIn("other", registry)
	s.click(other)
	s.settled(other)
	// the ready card of the other service is drawn after its state settles
	s.eventuallyCard(func(blocks string) bool { return strings.Contains(blocks, `"action_id":"open-test-app"`) })
	updates := len(s.slack.Updates())

	s.restartedTester(registry, "https://new-address.trycloudflare.com").Resume(s.Ctx, s.channels(registry))

	s.Len(s.slack.Updates(), updates)
	_, ok := s.restartedTester(registry, "").State(statusRunKey, prRepo)
	s.False(ok)
}

// mergeSeen polls the merged PR of the run once, with the tester as its test stopper.
func (s *PRTestTestSuite) mergeSeen(tester usecase.IPRTests) {
	ghDir := s.T().TempDir()
	s.T().Setenv("FAKE_GH_DIR", ghDir)
	s.Require().NoError(os.WriteFile(filepath.Join(ghDir, "view-7.json"), []byte(`{"state":"MERGED","headRefOid":"abc","createdAt":"`+prCreated+`",`+mergedView+`}`), 0o644))
	ask := s.newAsk()
	fakeGH, err := filepath.Abs(filepath.Join("testdata", "fake-gh.sh"))
	s.Require().NoError(err)
	registry := s.registry(s.appTest())
	watch := usecase.NewPRWatch(usecase.PRWatchData{
		Tests: tester, Registry: registry, Linear: linear.NewClient(s.linear.URL(), "k", nil), OwnerID: statusOwnerID,
		Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs, Asks: ask,
		Sessions: agterm.New(s.fakeAgterm(), "/tmp/ap-test.sock"), Waker: s.newWaker(), GH: gh.New(fakeGH, time.Second),
		Worktrees: git.New(), RepoPath: func(repo string) string { return filepath.Join(s.workspace, repo) }, Guard: ask, Now: s.Clock.Now,
	})
	s.Require().NoError(watch.Tick(s.Ctx))
}

func (s *PRTestTestSuite) requireSlotFree() {
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.False(held, "the test of a merged task holds the device")
}

func (s *PRTestTestSuite) TestMerge_ClosesTheRunningTestAndTheCardStaysMerged() {
	tester := s.newTester(s.registry(s.appTest()))
	s.click(tester)
	s.settled(tester)
	tester.Wait()

	s.mergeSeen(tester)

	s.requireSlotFree()
	updates := s.slack.Updates()
	last := updates[len(updates)-1]
	s.Equal(prCardTS, last.TS)
	s.Contains(last.Blocks, "Merged.")
	s.NotContains(last.Blocks, slackpost.TestAction)
}

func (s *PRTestTestSuite) TestMerge_ClosesATestThatStillStarts() {
	test := s.appTest()
	test.Start = "touch started; sleep 60"
	tester := s.newTester(s.registry(test))
	s.click(tester)
	s.Require().Eventually(func() bool {
		_, err := os.Stat(filepath.Join(s.checkout(), "started"))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)

	s.mergeSeen(tester)

	s.requireSlotFree()
	s.FileExists(filepath.Join(s.workspace, "stops.log"))
	for _, p := range s.slack.Posts() {
		s.NotContains(p.Text, "failed", "a test that the merge closed did not fail")
	}
	tester.Wait()
}

func (s *PRTestTestSuite) reworked(tester usecase.IPRTests, url, summary string) socket.Response {
	registry := s.registry(s.appTest())
	open := usecase.NewPROpen(usecase.PROpenData{
		Registry: registry, OwnerID: statusOwnerID, Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs,
		Verdicts: repository.NewVerdict(s.DB), Guard: s.newAsk(), TestPages: usecase.NewTestPages(testPageBase, registry),
		Tests: tester, Now: s.Clock.Now,
	})
	return socket.NewReworkHandler(open)(s.Ctx, socket.Request{Verb: socket.VerbRework, Key: string(statusRunKey), URL: url, Text: summary})
}

func (s *PRTestTestSuite) TestRework_ClosesTheOldTestAndPostsANewCardWithATestButton() {
	tester := s.newTester(s.registry(s.appTest()))
	s.click(tester)
	s.settled(tester)
	tester.Wait()

	resp := s.reworked(tester, prURL, "the button is blue")

	s.Require().Equal(socket.CodeOK, resp.Code, resp.Error)
	s.requireSlotFree()
	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Contains(posts[0].Text, "<@"+statusOwnerID+">")
	s.Contains(posts[0].Text, "Rework done: the button is blue")
	s.Equal(statusThreadTS, posts[0].ThreadTS)
	s.Contains(posts[0].Blocks, `"action_id":"`+slackpost.TestAction+`"`)
	s.Contains(posts[0].Blocks, `"action_id":"`+slackpost.MergeAction+`"`)
	updates := s.slack.Updates()
	last := updates[len(updates)-1]
	s.Equal(prCardTS, last.TS)
	s.Contains(last.Blocks, "Replaced by a newer version below.")
	s.NotContains(last.Blocks, "action_id")
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.NotEqual(prCardTS, repos[0].PRCard.TS, "later redraws go to the new card")

	s.click(tester)
	s.Equal(usecase.TestReady, s.settled(tester).Phase, "the new version can be tested at once")
}

func (s *PRTestTestSuite) TestUnconfiguredReviewRuntimeKeepsTheExistingReworkPath() {
	registry := s.registry(s.appTest())
	ghDir := s.T().TempDir()
	s.T().Setenv("FAKE_GH_DIR", ghDir)
	bin, err := filepath.Abs(filepath.Join("testdata", "fake-gh.sh"))
	s.Require().NoError(err)
	open := usecase.NewPROpen(usecase.PROpenData{
		Registry: registry, GH: gh.New(bin, time.Second), OwnerID: statusOwnerID, Slack: slackpost.NewPoster(s.slack.API()),
		Runs: s.runs, Verdicts: repository.NewVerdict(s.DB), Guard: s.newAsk(), Now: s.Clock.Now,
		Reviews: usecase.NewDocumentReviews(usecase.DocumentReviewsData{Registry: registry}),
	})

	response := socket.NewReworkHandler(open)(s.Ctx, socket.Request{Key: string(statusRunKey), URL: prURL, Text: "the draft changed"})

	s.Equal(socket.CodeOK, response.Code, response.Error)
	s.NoFileExists(filepath.Join(ghDir, "argv.log"))
}

func (s *PRTestTestSuite) TestRework_KeepsTheFeedbackAlreadyPointedAt() {
	watch := domain.PRWatch{State: "open", LastCommentID: muchLater, CheckedAt: s.Clock.Now()}
	s.Require().NoError(s.runs.SetPRWatch(s.Ctx, statusRunKey, prRepo, watch, s.Clock.Now()))

	s.Require().Equal(socket.CodeOK, s.reworked(nil, prURL, "x").Code)

	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(muchLater, repos[0].Watch.LastCommentID)
}

func (s *PRTestTestSuite) TestRework_RefusesAnotherPRAndAnEmptySummary() {
	resp := s.reworked(nil, "https://github.com/acme/acme-api/pull/8", "x")
	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "is not a PR of run")
	s.Equal(socket.CodeError, s.reworked(nil, prURL, "  ").Code)
	s.Empty(s.slack.Posts())
}

type expiryAlarm struct {
	at      time.Time
	channel chan time.Time
	stopped bool
	fired   bool
}

type expiryClock struct {
	mu     sync.Mutex
	now    time.Time
	alarms []*expiryAlarm
}

func (c *expiryClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *expiryClock) Timer(delay time.Duration) (<-chan time.Time, func()) {
	c.mu.Lock()
	alarm := &expiryAlarm{at: c.now.Add(delay), channel: make(chan time.Time, 1)}
	c.alarms = append(c.alarms, alarm)
	if delay <= 0 {
		alarm.fired = true
		alarm.channel <- c.now
	}
	c.mu.Unlock()
	return alarm.channel, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		alarm.stopped = true
	}
}

func (c *expiryClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, alarm := range c.alarms {
		if !alarm.stopped && !alarm.fired && !c.now.Before(alarm.at) {
			alarm.fired = true
			alarm.channel <- c.now
		}
	}
}

func (c *expiryClock) scheduled(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.alarms, func(a *expiryAlarm) bool { return !a.stopped && !a.fired && a.at.Equal(at) })
}

type expiryFixture struct {
	tester  *usecase.PRTest
	clock   *expiryClock
	control *usecase.ControlQueue
	data    usecase.PRTestData
	cancel  context.CancelFunc
	done    chan error
	once    sync.Once
}

func (f *expiryFixture) close() {
	f.once.Do(func() {
		f.cancel()
		<-f.done
		f.tester.Wait()
	})
}

func (s *PRTestTestSuite) newExpiryFixture(registry config.Registry, customize func(*usecase.PRTestData)) *expiryFixture {
	ctx, cancel := context.WithCancel(s.Ctx)
	clock := &expiryClock{now: s.Clock.Now()}
	control := usecase.NewControlQueue(usecase.ControlQueueData{Sessions: new(queuedRoom), Projects: priorities{}, Now: clock.Now})
	d := s.testerData("acme", registry)
	d.Now, d.Timer, d.Background, d.Control = clock.Now, clock.Timer, ctx, control
	d.GH = &documentReviewGit{}
	if customize != nil {
		customize(&d)
	}
	f := &expiryFixture{tester: usecase.NewPRTest(d), clock: clock, control: control, data: d, cancel: cancel, done: make(chan error, 1)}
	go func() { f.done <- f.tester.RunExpiry(ctx) }()
	return f
}

func (s *PRTestTestSuite) waitExpiryTimer(f *expiryFixture, at time.Time) {
	s.Require().Eventually(func() bool { return f.clock.scheduled(at) }, 5*time.Second, 5*time.Millisecond)
}

func (s *PRTestTestSuite) TestExpiry_StopsPRManualAndAutoTestsAtTheOriginalHour() {
	for _, kind := range []string{"PR", "manual default", "auto default"} {
		s.Run(kind, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			registry.Projects[0].AutoTest = kind == "auto default"
			f := child.newExpiryFixture(registry, nil)
			defer f.close()
			if kind == "PR" {
				child.click(f.tester)
				child.settled(f.tester)
			} else {
				child.True(child.testMain(f.tester, registry))
				child.eventuallyTestCard()
			}
			f.tester.Wait()
			slot, held, err := testslot.New(child.slots).Current()
			child.Require().NoError(err)
			child.Require().True(held)
			marks := usecase.NewTestMarks(usecase.TestMarksData{Workspace: "acme", Slots: testslot.New(child.slots), Runs: child.runs, Slack: slackpost.NewPoster(child.slack.API()), File: filepath.Join(child.T().TempDir(), "marks.json")})
			child.Require().NoError(marks.Update(child.Ctx))
			deadline := slot.At.Add(time.Hour)
			child.waitExpiryTimer(f, deadline)
			f.clock.Advance(time.Hour - time.Nanosecond)
			_, held, err = testslot.New(child.slots).Current()
			child.Require().NoError(err)
			child.True(held)
			child.NoFileExists(filepath.Join(child.workspace, "stops.log"))

			f.clock.Advance(time.Nanosecond)
			child.waitExpiryTimer(f, deadline.Add(time.Minute))

			child.requireSlotFree()
			stops, err := os.ReadFile(filepath.Join(child.workspace, "stops.log"))
			child.Require().NoError(err)
			child.Equal(1, strings.Count(string(stops), "\n"))
			child.Require().NoError(marks.Update(child.Ctx))
			child.True(slices.ContainsFunc(child.slack.Reactions(), func(r SlackReaction) bool { return r.Method == "remove" && r.Name == slackpost.ReactionTesting }))
			if kind == "PR" {
				state, ok := f.tester.State(statusRunKey, prRepo)
				child.True(ok)
				child.Equal(usecase.TestStopped, state.Phase)
				child.NotContains(child.lastUpdate(prCardTS).Blocks, slackpost.StopTestAction)
			} else {
				child.NotContains(child.lastUpdate(slot.CardTS).Blocks, slackpost.StopMainTestAction)
			}
		})
	}
}

func (s *PRTestTestSuite) TestExpiry_RepeatReuseAndRestorationCannotResetTheDeadline() {
	const repeatedThread = "1700002999.000100"
	registry := s.registry(s.appTest())
	f := s.newExpiryFixture(registry, nil)
	defer f.close()
	s.True(s.testMain(f.tester, registry))
	f.tester.Wait()
	original := s.storedCard()
	f.clock.Advance(20 * time.Minute)
	started, err := f.tester.TestMain(s.Ctx, usecase.MainTest{ChannelID: statusChannelID, ThreadTS: repeatedThread, Repo: registry.Projects[0].Repos[0]})
	s.Require().NoError(err)
	s.False(started)
	s.True(s.testMain(f.tester, registry))
	current, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.Require().True(held)
	s.Equal(original.At, current.At)
	s.Require().Len(current.Repeats, 1)
	current.At = f.clock.Now()
	s.Require().NoError(testslot.New(s.slots).Save(current))
	current, _, err = testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.Equal(original.At, current.At, "persisted card updates cannot move the original start")
	f.close()
	ctx, cancel := context.WithCancel(s.Ctx)
	defer cancel()
	d := f.data
	d.Background = ctx
	restored := usecase.NewPRTest(d)
	restored.Resume(ctx, s.channels(registry))
	done := make(chan error, 1)
	go func() { done <- restored.RunExpiry(ctx) }()
			defer func() {
				cancel()
				<-done
				restored.Wait()
			}()
	s.waitExpiryTimer(f, original.At.Add(time.Hour))

	f.clock.Advance(40 * time.Minute)
	s.waitExpiryTimer(f, original.At.Add(time.Hour+time.Minute))

	s.requireSlotFree()
	s.NotContains(s.lastUpdate(original.CardTS).Blocks, slackpost.StopMainTestAction)
	s.NotContains(s.lastUpdate(current.Repeats[0].TS).Blocks, slackpost.StopMainTestAction)
}

func (s *PRTestTestSuite) TestExpiry_StartupStopsOldTestsBeforeAnyRelaunch() {
	for _, kind := range []string{"PR", "default", "starting PR", "starting default"} {
		s.Run(kind, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			test := child.appTest()
			launches := filepath.Join(child.workspace, "launches.log")
			test.Start = fmt.Sprintf("echo launch >> %s", launches)
			registry := child.registry(test)
			f := child.newExpiryFixture(registry, nil)
			defer f.close()
			if strings.Contains(kind, "PR") {
				child.click(f.tester)
			} else {
				child.True(child.testMain(f.tester, registry))
			}
			f.tester.Wait()
			f.close()
			if strings.HasPrefix(kind, "starting") {
				slot, _, err := testslot.New(child.slots).Current()
				child.Require().NoError(err)
				slot.SHA, slot.CardTS = "", ""
				child.Require().NoError(testslot.New(child.slots).Save(slot))
				child.app.Close()
			}
			f.clock.Advance(2 * time.Hour)
			d := f.data
			d.Background = child.Ctx
			restored := usecase.NewPRTest(d)

			restored.Resume(child.Ctx, child.channels(registry))

			restored.Wait()
			child.requireSlotFree()
			body, err := os.ReadFile(launches)
			child.Require().NoError(err)
			child.Equal("launch\n", string(body))
		})
	}
}

func (s *PRTestTestSuite) TestExpiry_DeadTestRecoveryKeepsTheOriginalStart() {
	for _, kind := range []string{"PR resume", "default resume", "default reused request"} {
		s.Run(kind, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			test, kill := child.markedApp()
			registry := child.registry(test)
			f := child.newExpiryFixture(registry, nil)
			defer f.close()
			if kind == "PR resume" {
				child.click(f.tester)
			} else {
				child.True(child.testMain(f.tester, registry))
			}
			f.tester.Wait()
			original, held, err := testslot.New(child.slots).Current()
			child.Require().NoError(err)
			child.Require().True(held)
			f.clock.Advance(45 * time.Minute)
			kill()
			if kind == "default reused request" {
				_, err = f.tester.TestMain(child.Ctx, usecase.MainTest{ChannelID: statusChannelID, ThreadTS: "1700002999.000100", Repo: registry.Projects[0].Repos[0]})
				child.Require().NoError(err)
				f.tester.Wait()
			} else {
				f.close()
				ctx, cancel := context.WithCancel(child.Ctx)
				defer cancel()
				d := f.data
				d.Background = ctx
				restored := usecase.NewPRTest(d)
				restored.Resume(ctx, child.channels(registry))
				restored.Wait()
				done := make(chan error, 1)
				go func() { done <- restored.RunExpiry(ctx) }()
				defer func() {
					cancel()
					<-done
					restored.Wait()
				}()
			}
			current, _, err := testslot.New(child.slots).Current()
			child.Require().NoError(err)
			child.Equal(original.At, current.At)
			child.FileExists(filepath.Join(child.workspace, "app-up"))
			child.waitExpiryTimer(f, original.At.Add(time.Hour))

			f.clock.Advance(15 * time.Minute)
			child.waitExpiryTimer(f, original.At.Add(time.Hour+time.Minute))

			child.requireSlotFree()
			child.NoFileExists(filepath.Join(child.workspace, "app-up"))
		})
	}
}

func (s *PRTestTestSuite) TestExpiry_CancelsInFlightBuildsAndRunsTheGuardedStop() {
	for _, kind := range []string{"PR", "default"} {
		s.Run(kind, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			test := child.appTest()
			test.Start = "touch building; sleep 600"
			registry := child.registry(test)
			f := child.newExpiryFixture(registry, func(d *usecase.PRTestData) { d.Timeout = 2 * time.Hour })
			defer f.close()
			if kind == "PR" {
				child.click(f.tester)
			} else {
				child.True(child.testMain(f.tester, registry))
			}
			child.Require().Eventually(func() bool {
				_, err := os.Stat(filepath.Join(child.checkout(), "building"))
				return err == nil
			}, 5*time.Second, 5*time.Millisecond)
			deadline := f.clock.Now().Add(time.Hour)
			child.waitExpiryTimer(f, deadline)

			f.clock.Advance(time.Hour)
			child.waitExpiryTimer(f, deadline.Add(time.Minute))

			f.tester.Wait()
			child.requireSlotFree()
			child.FileExists(filepath.Join(child.workspace, "stops.log"))
			for _, post := range child.slack.Posts() {
				child.NotContains(post.Text, "failed", "expiry cancels this build without pretending its stop failed")
			}
		})
	}
}

func (s *PRTestTestSuite) TestExpiry_FailedStopKeepsProtectionQueuesNativeFaultAndRetries() {
	allow := filepath.Join(s.workspace, "allow-stop")
	attempts := filepath.Join(s.workspace, "attempts.log")
	test := s.appTest()
	test.Stop = fmt.Sprintf("echo attempt >> %s; test -f %s", attempts, allow)
	registry := s.registry(test)
	f := s.newExpiryFixture(registry, nil)
	defer f.close()
	s.click(f.tester)
	f.tester.Wait()
	deadline := f.clock.Now().Add(time.Hour)
	s.waitExpiryTimer(f, deadline)
	f.clock.Advance(time.Hour)
	s.waitExpiryTimer(f, deadline.Add(15*time.Second))
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	state, _ := f.tester.State(statusRunKey, prRepo)
	s.Equal(usecase.TestFailed, state.Phase)
	restart := socket.NewRestartHandler(socket.RestartData{Steps: socket.NewSteps(), Tests: testslot.New(s.slots), Messages: new(unanswered), Workspace: "acme", Limit: time.Second, Restart: func() { s.Fail("failed expiry must keep restart protection") }})
	s.Equal(socket.CodeError, restart(s.Ctx, socket.Request{}).Code)
	ctx, cancel := context.WithTimeout(s.Ctx, time.Second)
	defer cancel()
	line, err := f.control.Take(ctx)
	s.Require().NoError(err)
	s.Contains(line, "autopilot fault ACM-9")
	f.clock.Advance(14 * time.Second)
	body, err := os.ReadFile(attempts)
	s.Require().NoError(err)
	s.Equal("attempt\n", string(body))
	f.clock.Advance(time.Second)
	s.waitExpiryTimer(f, deadline.Add(30*time.Second))
	ctx, stop := context.WithTimeout(s.Ctx, 20*time.Millisecond)
	defer stop()
	_, err = f.control.Take(ctx)
	s.Require().ErrorIs(err, context.DeadlineExceeded, "one slot's failed recovery must not spam the control room")
	s.Require().NoError(os.WriteFile(allow, []byte("allow"), 0o600))

	f.clock.Advance(15 * time.Second)
	s.waitExpiryTimer(f, deadline.Add(90*time.Second))

	s.requireSlotFree()
	state, _ = f.tester.State(statusRunKey, prRepo)
	s.Equal(usecase.TestStopped, state.Phase)
}

func (s *PRTestTestSuite) TestExpiry_HungStopIsBoundedAndRetainsTheReservation() {
	test := s.appTest()
	test.Stop = "sleep 600"
	registry := s.registry(test)
	f := s.newExpiryFixture(registry, func(d *usecase.PRTestData) { d.StopTimeout = 50 * time.Millisecond })
	defer f.close()
	s.True(s.testMain(f.tester, registry))
	f.tester.Wait()
	deadline := f.clock.Now().Add(time.Hour)
	s.waitExpiryTimer(f, deadline)

	f.clock.Advance(time.Hour)
	s.waitExpiryTimer(f, deadline.Add(15*time.Second))

	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	ctx, cancel := context.WithTimeout(s.Ctx, time.Second)
	defer cancel()
	line, err := f.control.Take(ctx)
	s.Require().NoError(err)
	s.Contains(line, "autopilot test expiry fault")
}

func (s *PRTestTestSuite) TestExpiry_OnlyTheOwningWorkspaceStopsTheSharedSlot() {
	registry := s.registry(s.appTest())
	f := s.newExpiryFixture(registry, nil)
	defer f.close()
	s.click(f.tester)
	f.tester.Wait()
	f.close()
	f.clock.Advance(time.Hour)
	d := f.data
	d.Background = s.Ctx
	d.Workspace = "other"
	other := usecase.NewPRTest(d)

	_, err := other.CheckExpiry(s.Ctx)
	s.Require().NoError(err)
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.True(held)
	s.NoFileExists(filepath.Join(s.workspace, "stops.log"))
	d.Workspace = "acme"
	_, err = usecase.NewPRTest(d).CheckExpiry(s.Ctx)
	s.Require().NoError(err)
	s.requireSlotFree()
}

func (s *PRTestTestSuite) TestExpiry_MissingInvalidAndFutureStartsExpireImmediately() {
	for _, timestamp := range []string{"missing", "invalid", "future"} {
		s.Run(timestamp, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			first := child.newTester(registry)
			child.True(child.testMain(first, registry))
			first.Wait()
			path := filepath.Join(child.slots, "test-slot.json")
			raw, err := os.ReadFile(path)
			child.Require().NoError(err)
			var fields map[string]json.RawMessage
			child.Require().NoError(json.Unmarshal(raw, &fields))
			switch timestamp {
			case "missing":
				delete(fields, "At")
			case "invalid":
				fields["At"] = json.RawMessage(`"not-a-time"`)
			case "future":
				fields["At"], err = json.Marshal(child.Clock.Now().Add(time.Hour))
				child.Require().NoError(err)
			}
			raw, err = json.Marshal(fields)
			child.Require().NoError(err)
			child.Require().NoError(os.WriteFile(path, raw, 0o600))

			child.newTester(registry).Resume(child.Ctx, child.channels(registry))

			child.requireSlotFree()
			child.FileExists(filepath.Join(child.workspace, "stops.log"))
		})
	}
}

func (s *PRTestTestSuite) TestExpiry_BothNativeHarnessFlowsUseTheSameHourCap() {
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			child := new(PRTestTestSuite)
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			registry := child.registry(child.appTest())
			f := child.newExpiryFixture(registry, nil)
			defer f.close()
			control := new(CLISuite)
			control.SetT(s.T())
			control.SetupTest()
			defer control.TearDownTest()
			mux := socket.NewMux()
			mux.Register(socket.VerbPRTest, socket.NewPRTestHandler(f.tester))
			mux.Register(socket.VerbTestStop, socket.NewTestStopHandler(f.tester))
			control.start(mux)
			env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}
			code, _, errOut := control.cliRun(env, control.workspace, "pr-test", string(statusRunKey), "--repo", prRepo)
			child.Require().Equal(0, code, errOut)
			f.tester.Wait()
			deadline := f.clock.Now().Add(time.Hour)
			child.waitExpiryTimer(f, deadline)

			f.clock.Advance(time.Hour)
			child.waitExpiryTimer(f, deadline.Add(time.Minute))

			child.requireSlotFree()
			state, ok := f.tester.State(statusRunKey, prRepo)
			child.True(ok)
			child.Equal(usecase.TestStopped, state.Phase)
			code, out, errOut := control.cliRun(env, control.workspace, "test-stop")
			child.Equal(0, code, errOut)
			child.Contains(out, "no test")
		})
	}
}

func (s *PRTestTestSuite) TestExpiry_ReleasesTheSlotBeforeTheLaneResumesQA() {
	allow := filepath.Join(s.workspace, "allow-stop")
	test := s.appTest()
	test.Stop = fmt.Sprintf("test -f %s && pwd >> %s", allow, filepath.Join(s.workspace, "stops.log"))
	registry := s.registry(test)
	f := s.newExpiryFixture(registry, nil)
	defer f.close()
	s.True(s.testMain(f.tester, registry))
	f.tester.Wait()
	s.Require().NoError(s.runs.SetPause(s.Ctx, statusRunKey, domain.PauseTest, nil, f.clock.Now()))
	s.Require().NoError(s.runs.SetPauseHit(s.Ctx, statusRunKey, f.clock.Now()))
	device := &fakeDevice{sample: calmDevice}
	waker := new(fakeWaker)
	watch := usecase.NewResourceWatch(usecase.ResourceWatchData{
		Limits: testLimits, Projects: config.NewProjectStore(registry), Sampler: device, Processes: device,
		Runs: s.runs, Waker: waker, Tests: testslot.New(s.slots), Steps: socket.NewSteps(), Sessions: new(fakeCloser), Guard: s.newAsk(), Now: f.clock.Now,
	})
	s.Require().NoError(watch.Tick(s.Ctx))
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseTest, run.Pause)
	s.Empty(waker.lines)
	deadline := f.clock.Now().Add(time.Hour)
	s.waitExpiryTimer(f, deadline)

	f.clock.Advance(time.Hour)
	s.waitExpiryTimer(f, deadline.Add(15*time.Second))
	s.Require().NoError(watch.Tick(s.Ctx))
	run, err = s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseTest, run.Pause, "QA must stay parked while the expired test's stop still fails")
	s.Empty(waker.lines)
	s.Require().NoError(os.WriteFile(allow, []byte("allow"), 0o600))
	f.clock.Advance(15 * time.Second)
	s.waitExpiryTimer(f, deadline.Add(75*time.Second))
	s.Require().NoError(watch.Tick(s.Ctx))

	s.requireSlotFree()
	run, err = s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseNone, run.Pause)
	s.Contains(waker.lines, "ACM-9: autopilot resumed ACM-9: continue the run")
	s.Empty(device.killed)
}
