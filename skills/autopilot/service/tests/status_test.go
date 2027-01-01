package tests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	statusOwnerID   = "U-OWNER"
	statusChannelID = "C1"
	statusThreadTS  = "1700002000.001000"
	statusRunKey    = domain.IssueKey("ACM-9")
	manualDeploy    = "run make release"
)

type statusBase struct {
	Suite
	slack  *FakeSlack
	linear *FakeLinear
	runs   *repository.Run
	asks   *repository.Ask
	// current is the status name the fake Linear reports for the issue.
	current string
	base    string
}

type StatusTestSuite struct {
	statusBase
	catchUpRuns int
}

func TestStatusTestSuite(t *testing.T) {
	suite.Run(t, new(StatusTestSuite))
}

func testRegistry() config.Registry {
	var b config.Registry
	b.Linear.Statuses = map[string]string{
		"todo": "Todo", "planning": "Planning", "implementing": "In Progress", "qa": "In QA", "review": "In Review",
		"pr": "PR Open", "blocked": "Blocked", "done": "Done", "canceled": "Canceled",
	}
	b.Projects = []config.Project{{SlackChannel: "widgets", LinearTeam: "ACM", Repos: []config.Repo{{
		Name: "acme-api", DefaultBranch: "main", Deploy: config.RepoDeploy{Manual: manualDeploy, Timeout: time.Hour},
	}}}}
	return b
}

func (s *statusBase) SetupTest() {
	s.Suite.SetupTest()
	s.base = s.T().TempDir()
	s.T().Setenv("FAKE_AGTERM_DIR", s.T().TempDir())
	s.Require().NoError(os.WriteFile(filepath.Join(os.Getenv("FAKE_AGTERM_DIR"), "tree.json"), []byte(treeIdle), 0o600))
	s.current = "In Progress"
	s.slack = NewFakeSlack(s.T())
	s.linear = NewFakeLinear(s.T())
	s.linear.On("IssueByKey", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{
			"id": "iss-1", "identifier": "ACM-9", "title": "Add a health endpoint", "url": "https://linear.example/ACM-9",
			"branchName": "kim/acm-9", "state": map[string]any{"name": s.current},
		}}}
	})
	s.linear.On("TeamByKey", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"teams": map[string]any{"nodes": []map[string]any{{"id": "team-1", "key": "ACM", "name": "Acme"}}}}}
	})
	nodes := []map[string]any{}
	for _, name := range []string{"Todo", "Planning", "In Progress", "In QA", "In Review", "PR Open", "Blocked", "Done", "Canceled"} {
		nodes = append(nodes, map[string]any{"id": "st-" + name, "name": name, "type": "started"})
	}
	s.linear.On("WorkflowStates", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"workflowStates": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}}
	})
	s.linear.On("SetState", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issueUpdate": map[string]any{"success": true}}}
	})
	s.runs = repository.NewRun(s.DB)
	s.asks = repository.NewAsk(s.DB)
	s.createRun(statusRunKey, "implementing")
}

func (s *statusBase) createRun(key domain.IssueKey, phase domain.Phase) {
	_, err := s.runs.Create(s.Ctx, domain.Run{
		IssueKey: key, Product: "widgets", ChannelID: statusChannelID, RequestTS: statusThreadTS, ThreadTS: statusThreadTS, Phase: phase,
	}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetSession(s.Ctx, key, "sess-1", s.base, s.Clock.Now()))
}

func (s *statusBase) newAsk() *usecase.Ask {
	fakeBin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
	s.Require().NoError(err)
	return usecase.NewAsk(usecase.AskData{
		OwnerID:  statusOwnerID,
		Sessions: agterm.New(fakeBin, "/tmp/ap-test.sock"),
		Waker:    s.newWaker(),
		Registry: testRegistry(),
		Linear:   linear.NewClient(s.linear.URL(), "k", nil),
		Slack:    slackpost.NewPoster(s.slack.API()),
		Runs:     s.runs,
		Asks:     s.asks,
		Now:      s.Clock.Now,
	})
}

func (s *statusBase) newCanceller(ask *usecase.Ask) *usecase.Canceller {
	fakeBin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
	s.Require().NoError(err)
	return usecase.NewCanceller(usecase.CancellerData{
		Registry: testRegistry(),
		Linear:   linear.NewClient(s.linear.URL(), "k", nil),
		Slack:    slackpost.NewPoster(s.slack.API()),
		Runs:     s.runs,
		Asks:     ask,
		Sessions: agterm.New(fakeBin, "/tmp/ap-test.sock"),
		Guard:    ask,
		Now:      s.Clock.Now,
	})
}

func (s *statusBase) newStatus(ask *usecase.Ask, loopCap int) *usecase.Status {
	return usecase.NewStatus(usecase.StatusData{
		Registry: testRegistry(),
		LoopCap:  loopCap,
		Linear:   linear.NewClient(s.linear.URL(), "k", nil),
		Slack:    slackpost.NewPoster(s.slack.API()),
		Runs:     s.runs,
		Asks:     s.asks,
		Guard:    ask,
		Waker:    s.newWaker(),
		Now:      s.Clock.Now,
	})
}

// newWaker is the run starter with what a delivery to a live session needs.
func (s *statusBase) newWaker() *usecase.RunStarter {
	return usecase.NewRunStarter(usecase.RunStarterData{
		Runs:     s.runs,
		Sessions: agterm.New(s.fakeAgterm(), "/tmp/ap-test.sock"),
		Inbox:    usecase.NewRunInbox(usecase.RunInboxData{Runs: s.runs, Now: s.Clock.Now}),
		Now:      s.Clock.Now,
	})
}

// inboxText is what waits in the inbox of the run session, one line each.
func (s *statusBase) inboxText() string {
	lines := inboxLines(s.T(), s.base)
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func (s *statusBase) fakeAgterm() string {
	fakeBin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
	s.Require().NoError(err)
	return fakeBin
}

func (s *statusBase) stateChanges() []string {
	var out []string
	for _, r := range s.linear.Requests() {
		if r.Operation == "SetState" {
			out = append(out, r.Variables["stateId"].(string))
		}
	}
	return out
}

func (s *statusBase) texts() []string {
	var out []string
	for _, p := range s.slack.Posts() {
		s.Equal(statusThreadTS, p.ThreadTS)
		out = append(out, p.Text)
	}
	return out
}

func (s *statusBase) phase() domain.Phase {
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	return run.Phase
}

func (s *statusBase) move(uc *usecase.Status, phase string) {
	s.Require().NoError(uc.Move(s.Ctx, statusRunKey, phase))
}

func (s *StatusTestSuite) TestQAPhaseSetsStatusOnceAndPostsNothing() {
	uc := s.newStatus(s.newAsk(), 3)

	s.move(uc, "qa")
	s.move(uc, "qa")

	s.Equal([]string{"st-In QA"}, s.stateChanges())
	s.Empty(s.texts())
	s.Equal(domain.Phase("qa"), s.phase())
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(domain.Phase("implementing"), run.PreviousPhase)
}

func (s *StatusTestSuite) TestUnknownPhaseIsRefused() {
	uc := s.newStatus(s.newAsk(), 3)

	err := uc.Move(s.Ctx, statusRunKey, "shipping")

	s.Require().Error(err)
	s.Contains(err.Error(), "shipping")
	s.Empty(s.stateChanges())
	s.Empty(s.texts())
	s.Equal(domain.Phase("implementing"), s.phase())
}

func (s *StatusTestSuite) TestPhaseMovesPostNothing() {
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, "api", "https://github.example/acme/api/pull/4", s.Clock.Now()))
	uc := s.newStatus(s.newAsk(), 3)

	for _, phase := range []string{"planning", "implementing", "qa", "review", "pr"} {
		s.move(uc, phase)
	}

	s.Equal([]string{"st-Planning", "st-In Progress", "st-In QA", "st-In Review", "st-PR Open"}, s.stateChanges())
	s.Empty(s.texts())
}

func (s *StatusTestSuite) TestMoveToImplementingPostsNothing() {
	_, err := s.runs.Create(s.Ctx, domain.Run{
		IssueKey: "ACM-10", Product: "widgets", ChannelID: statusChannelID, RequestTS: "1700003000.000100", ThreadTS: statusThreadTS, Phase: "planning",
	}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetSession(s.Ctx, "ACM-10", "sess-2", s.base, s.Clock.Now()))
	uc := s.newStatus(s.newAsk(), 3)

	s.Require().NoError(uc.Move(s.Ctx, "ACM-10", "implementing"))

	s.Equal([]string{"st-In Progress"}, s.stateChanges())
	s.Empty(s.texts())
}

func (s *StatusTestSuite) TestBlockedPostsTheStuckLine() {
	uc := s.newStatus(s.newAsk(), 3)

	s.move(uc, "blocked")

	s.Equal(domain.Phase("blocked"), s.phase())
	s.Equal([]string{"st-Blocked"}, s.stateChanges())
	s.Equal([]string{"⛔ ACM-9 is stuck. Resume it from the control room when it is fixed."}, s.texts())
}

func (s *StatusTestSuite) TestLoopCounters() {
	uc := s.newStatus(s.newAsk(), 3)

	s.move(uc, "qa")
	s.move(uc, "implementing") // gate loop
	s.move(uc, "qa")
	s.move(uc, "review")
	s.move(uc, "qa") // review loop
	s.move(uc, "review")
	s.move(uc, "implementing") // review loop
	s.move(uc, "pr")
	s.move(uc, "implementing") // pr loop

	loops, err := s.runs.Loops(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(map[domain.Loop]int{domain.LoopGate: 1, domain.LoopReview: 2, domain.LoopPR: 1}, loops)
}

func (s *StatusTestSuite) TestGateLoopPastCapBlocksTheRun() {
	uc := s.newStatus(s.newAsk(), 2)
	for i := 0; i < 2; i++ {
		s.move(uc, "qa")
		s.move(uc, "implementing")
	}
	s.move(uc, "qa")

	s.move(uc, "implementing") // third gate loop, cap is 2

	s.Equal(domain.Phase("blocked"), s.phase())
	s.Equal("st-Blocked", s.stateChanges()[len(s.stateChanges())-1])
	s.Equal([]string{"⛔ ACM-9 is stuck: the gate loop ran 3 times, the cap is 2. Resume it from the control room when it is fixed."}, s.texts())
}

func (s *StatusTestSuite) TestOwnerMessageReviewLoopsPastCapDoNotBlock() {
	ask := s.newAsk()
	uc := s.newStatus(ask, 3)

	// owner fix rounds once blocked TECH-196 as a failed review loop
	for i := 0; i < 4; i++ {
		s.move(uc, "review")
		s.Require().NoError(ask.ThreadReply(s.Ctx, controllerslack.Message{
			ChannelID: statusChannelID, UserID: statusOwnerID, Text: "add a graph", TS: fmt.Sprintf("1700002100.00010%d", i), ThreadTS: statusThreadTS,
		}))
		s.move(uc, "implementing")
	}

	s.Equal(domain.Phase("implementing"), s.phase())
}

func (s *StatusTestSuite) TestReviewerLoopsPastCapBlockTheRun() {
	uc := s.newStatus(s.newAsk(), 3)
	for i := 0; i < 3; i++ {
		s.move(uc, "review")
		s.move(uc, "implementing")
	}
	s.move(uc, "review")

	s.move(uc, "implementing")

	s.Equal(domain.Phase("blocked"), s.phase())

	phase, loops := s.moveThroughReviews(s.nextKey(), []bool{false, false, false, true, false})

	s.Equal(domain.Phase("blocked"), phase)
	s.Equal(catchUpCap+1, loops)
}

func (s *StatusTestSuite) TestPRLoopHasNoCap() {
	uc := s.newStatus(s.newAsk(), 1)
	for i := 0; i < 3; i++ {
		s.move(uc, "pr")
		s.move(uc, "implementing")
	}

	s.Equal(domain.Phase("implementing"), s.phase())
}

func (s *StatusTestSuite) TestStatusDuringOpenAskKeepsLinearBlocked() {
	ask := s.newAsk()
	uc := s.newStatus(ask, 3)
	_, err := s.asks.Create(s.Ctx, repository.CreateAskData{IssueKey: statusRunKey, Question: "Which database?", Now: s.Clock.Now()})
	s.Require().NoError(err)

	s.move(uc, "qa")

	s.Equal(domain.Phase("qa"), s.phase())
	s.Empty(s.stateChanges())
	s.Empty(s.texts())
}

func (s *StatusTestSuite) TestBlockedPhaseIsRefusedDuringOpenAsk() {
	uc := s.newStatus(s.newAsk(), 3)
	_, err := s.asks.Create(s.Ctx, repository.CreateAskData{IssueKey: statusRunKey, Question: "q", Now: s.Clock.Now()})
	s.Require().NoError(err)

	err = uc.Move(s.Ctx, statusRunKey, "blocked")

	s.Require().Error(err)
	s.Equal(domain.Phase("implementing"), s.phase())
}

func (s *StatusTestSuite) TestPostSendsPlainLineAndResetsTimer() {
	uc := s.newStatus(s.newAsk(), 3)
	s.Clock.Advance(20 * time.Minute)

	s.Require().NoError(uc.Post(s.Ctx, statusRunKey, "tests are running"))

	s.Equal([]string{"tests are running"}, s.texts())
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(s.Clock.Now(), run.LastPostAt)
}

func (s *StatusTestSuite) TestEndedRunIsRefused() {
	uc := s.newStatus(s.newAsk(), 3)
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))

	s.Require().Error(uc.Move(s.Ctx, statusRunKey, "qa"))
	s.Require().Error(uc.Post(s.Ctx, statusRunKey, "hello"))
	s.Empty(s.texts())
}

func (s *StatusTestSuite) TestSocketHandlers() {
	uc := s.newStatus(s.newAsk(), 3)

	moved := socket.NewStatusHandler(uc)(s.Ctx, socket.Request{Verb: socket.VerbStatus, Key: string(statusRunKey), Phase: "qa"})
	posted := socket.NewPostHandler(uc)(s.Ctx, socket.Request{Verb: socket.VerbPost, Key: string(statusRunKey), Text: "halfway"})
	refused := socket.NewStatusHandler(uc)(s.Ctx, socket.Request{Verb: socket.VerbStatus, Key: string(statusRunKey), Phase: "shipping"})

	s.Equal(socket.CodeOK, moved.Code)
	s.Equal(socket.CodeOK, posted.Code)
	s.Equal(socket.CodeError, refused.Code)
	s.Contains(refused.Error, "shipping")
	s.Equal([]string{"halfway"}, s.texts())
}

func (s *StatusTestSuite) TestCapHitDuringOpenAskBlocksWhenTheAskCloses() {
	ask := s.newAsk()
	uc := s.newStatus(ask, 1)
	s.move(uc, "qa")
	s.move(uc, "implementing") // gate loop 1, within the cap
	s.move(uc, "qa")
	_, err := s.asks.Create(s.Ctx, repository.CreateAskData{IssueKey: statusRunKey, Question: "Which database?", Now: s.Clock.Now()})
	s.Require().NoError(err)
	changesBefore := len(s.stateChanges())

	s.move(uc, "implementing") // gate loop 2 passes the cap while the ask is open

	s.Equal(domain.Phase("blocked"), s.phase())
	s.Len(s.stateChanges(), changesBefore, "the ask owns Linear while it is open")
	reply := controllerslack.Message{ChannelID: statusChannelID, UserID: statusOwnerID, Text: "pg", TS: "1700002500.000100", ThreadTS: statusThreadTS}
	s.Require().NoError(ask.ThreadReply(s.Ctx, reply))

	s.Equal(domain.Phase("blocked"), s.phase())
	changes := s.stateChanges()
	s.Require().Len(changes, changesBefore+1)
	s.Equal("st-Blocked", changes[len(changes)-1])
}

func (s *StatusTestSuite) TestBlockedRunRefusesStatusMoves() {
	uc := s.newStatus(s.newAsk(), 1)
	s.move(uc, "qa")
	s.move(uc, "implementing")
	s.move(uc, "qa")
	s.move(uc, "implementing")
	s.Require().Equal(domain.Phase("blocked"), s.phase())
	posts := len(s.texts())

	err := uc.Move(s.Ctx, statusRunKey, "implementing")

	s.Require().Error(err)
	s.Contains(err.Error(), "blocked")
	s.Equal(domain.Phase("blocked"), s.phase())
	s.Len(s.texts(), posts)
}

func (s *StatusTestSuite) TestTerminalPhasesAreRefused() {
	uc := s.newStatus(s.newAsk(), 3)

	for _, phase := range []string{"done", "canceled"} {
		err := uc.Move(s.Ctx, statusRunKey, phase)

		s.Require().Error(err)
		s.Contains(err.Error(), phase)
	}
	s.Equal(domain.Phase("implementing"), s.phase())
	s.Empty(s.texts())
	s.Empty(s.stateChanges())
}

// flakySlack fails its posts while fail is set.
type flakySlack struct {
	inner usecase.IStatusSlack
	fail  bool
}

func (f *flakySlack) Thread(ctx context.Context, channelID, threadTS, text string) error {
	if f.fail {
		return errors.New("slack is down")
	}
	return f.inner.Thread(ctx, channelID, threadTS, text)
}

func (s *StatusTestSuite) TestFailedStuckPostLeavesTheBlockRetryable() {
	slack := &flakySlack{inner: slackpost.NewPoster(s.slack.API()), fail: true}
	uc := usecase.NewStatus(usecase.StatusData{
		Registry: testRegistry(), LoopCap: 3, Linear: linear.NewClient(s.linear.URL(), "k", nil),
		Slack: slack, Runs: s.runs, Asks: s.asks, Guard: s.newAsk(), Now: s.Clock.Now,
	})
	s.Require().Error(uc.Move(s.Ctx, statusRunKey, "blocked"))

	s.Equal(domain.Phase("implementing"), s.phase())
	s.Empty(s.stateChanges())

	slack.fail = false
	s.move(uc, "blocked")

	s.Equal(domain.Phase("blocked"), s.phase())
	s.Equal([]string{"st-Blocked"}, s.stateChanges())
	s.Len(s.texts(), 1)
}

type fakeControlRoom struct {
	sent []controlNotice
	err  error
}

type controlNotice struct {
	project string
	line    string
}

func (f *fakeControlRoom) Send(_ context.Context, project, line string) error {
	f.sent = append(f.sent, controlNotice{project: project, line: line})
	return f.err
}

func (s *statusBase) runGit(dir string, args ...string) string {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	s.Require().NoError(err, "git %v: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

const (
	catchUpRepoName = "acme-api"
	catchUpWebRepo  = "acme-web"
	catchUpCap      = 3
	headMark        = "<HEAD>"
	reviewedMark    = "<REVIEWED>"
	olderMark       = "<OLDER>"
	shortMark       = "<SHORT>"
	blockingFinding = "- P1 the health handler drops the store error (cmd/api/health.go:41)"
)

type catchUpRepo struct {
	seed string
	dir  string
}

type reviewReport struct {
	status   string
	verdict  string
	repoLine string
	blocking string
}

func (r reviewReport) text() string {
	return fmt.Sprintf(`### Status

%s

### Verdict

%s
%s

### Summary

The range adds a health endpoint and its tests. The gate passed at the reviewed commit.

### Earlier findings

first run

### Blocking

%s

### Completion

- AC1: PASS — the endpoint answers 200 with the store state.

### Follow-ups

- P2 the handler name repeats its package name.
`, r.status, r.verdict, r.repoLine, r.blocking)
}

func passReport(repoLine string) reviewReport {
	return reviewReport{status: "done", verdict: "PASS", repoLine: repoLine, blocking: "none"}
}

func failReport(repoLine string) reviewReport {
	return reviewReport{status: "done", verdict: "FAIL", repoLine: repoLine, blocking: blockingFinding}
}

// catchUpCase describes the facts of one review → implementing move; its zero value is a passed gate at HEAD and a
// repo behind its default branch. lightMerges catch-up merges with a light merge gate each lie between the reviewed
// commit and HEAD.
type catchUpCase struct {
	name        string
	upToDate    bool
	noGate      bool
	gateFailed  bool
	gateAtOlder bool
	lightMerges int
	reports     map[string]reviewReport
}

var validCatchUp = catchUpCase{reports: map[string]reviewReport{
	"reviewer-1.md": passReport(fmt.Sprintf("%s at %s", catchUpRepoName, headMark)),
}}

func (s *StatusTestSuite) nextKey() domain.IssueKey {
	s.catchUpRuns++
	return domain.IssueKey(fmt.Sprintf("ACM-%d", 100+s.catchUpRuns))
}

func (s *StatusTestSuite) commitFile(dir, name, text string) {
	s.Require().NoError(os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644))
	s.runGit(dir, "add", name)
	s.runGit(dir, "commit", "-m", name)
}

func (s *StatusTestSuite) newCatchUpRepo(base, name string) catchUpRepo {
	origin := filepath.Join(s.T().TempDir(), fmt.Sprintf("%s.git", name))
	s.runGit(s.T().TempDir(), "init", "--bare", "-b", "main", origin)
	seed := s.T().TempDir()
	s.runGit(seed, "init", "-b", "main")
	s.runGit(seed, "remote", "add", "origin", origin)
	s.commitFile(seed, "a.txt", "base\n")
	s.runGit(seed, "push", "-u", "origin", "main")

	dir := filepath.Join(base, name)
	s.runGit(s.T().TempDir(), "clone", "-b", "main", origin, dir)
	s.runGit(dir, "checkout", "-b", "feat/acm-9")
	s.commitFile(dir, "feat.txt", "feature\n")
	return catchUpRepo{seed: seed, dir: dir}
}

func (s *StatusTestSuite) moveOrigin(repo catchUpRepo, name string) {
	s.commitFile(repo.seed, name, "upstream\n")
	s.runGit(repo.seed, "push", "origin", "main")
	s.runGit(repo.dir, "fetch", "origin", "main")
}

func (s *StatusTestSuite) newReviewRun(key domain.IssueKey, loops int) string {
	base := s.T().TempDir()
	_, err := s.runs.Create(s.Ctx, domain.Run{
		IssueKey: key, Product: "widgets", ChannelID: statusChannelID,
		RequestTS: fmt.Sprintf("1700003000.%s", key), ThreadTS: statusThreadTS, Phase: "review",
	}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetSession(s.Ctx, key, "sess-catchup", base, s.Clock.Now()))
	for range loops {
		_, err := s.runs.IncLoop(s.Ctx, key, domain.LoopReview, s.Clock.Now())
		s.Require().NoError(err)
	}
	s.Require().NoError(os.MkdirAll(filepath.Join(base, "run"), 0o755))
	return base
}

func (s *StatusTestSuite) newCatchUpStatus(registry config.Registry) *usecase.Status {
	return usecase.NewStatus(usecase.StatusData{
		Registry: registry,
		LoopCap:  catchUpCap,
		Linear:   linear.NewClient(s.linear.URL(), "k", nil),
		Slack:    slackpost.NewPoster(s.slack.API()),
		Runs:     s.runs,
		Asks:     s.asks,
		Guard:    s.newAsk(),
		Waker:    s.newWaker(),
		Verdicts: repository.NewVerdict(s.DB),
		Git:      git.New(),
		Now:      s.Clock.Now,
	})
}

func (s *StatusTestSuite) saveGate(key domain.IssueKey, repo, sha string, status domain.CheckStatus) {
	s.Require().NoError(repository.NewVerdict(s.DB).Save(s.Ctx, domain.Verdict{
		IssueKey: key, Repo: repo, SHA: sha, Checks: []domain.CheckResult{{Name: "test", Status: status}},
	}, s.Clock.Now()))
}

// saveMergeGate stores a passed gate of the catch-up repo at sha; a non-empty mergeParent makes it the light merge gate
// of a catch-up merge onto that gated first parent.
func (s *StatusTestSuite) saveMergeGate(key domain.IssueKey, sha, mergeParent string) {
	s.Require().NoError(repository.NewVerdict(s.DB).Save(s.Ctx, domain.Verdict{
		IssueKey: key, Repo: catchUpRepoName, SHA: sha, MergeParent: mergeParent,
		Checks: []domain.CheckResult{{Name: "test", Status: domain.CheckPass}},
	}, s.Clock.Now()))
}

func (s *StatusTestSuite) writeReport(base, name, text string) {
	s.Require().NoError(os.WriteFile(filepath.Join(base, "run", name), []byte(text), 0o644))
}

func (s *StatusTestSuite) reviewState(key domain.IssueKey) (domain.Phase, int) {
	run, err := s.runs.FindByKey(s.Ctx, key)
	s.Require().NoError(err)
	loops, err := s.runs.Loops(s.Ctx, key)
	s.Require().NoError(err)
	return run.Phase, loops[domain.LoopReview]
}

// moveAfterReview sets up a run at the review loop cap with the facts of c and moves it from review to implementing.
func (s *StatusTestSuite) moveAfterReview(key domain.IssueKey, c catchUpCase) (domain.Phase, int) {
	base := s.newReviewRun(key, catchUpCap)
	repo := s.newCatchUpRepo(base, catchUpRepoName)
	older := s.runGit(repo.dir, "rev-parse", "HEAD")
	s.commitFile(repo.dir, "fix.txt", "fix\n")
	head := s.runGit(repo.dir, "rev-parse", "HEAD")
	reviewed := head
	mergeParent := ""
	for i := range c.lightMerges {
		s.saveMergeGate(key, head, mergeParent)
		s.moveOrigin(repo, fmt.Sprintf("catch-up-%d.txt", i))
		s.runGit(repo.dir, "merge", "--no-edit", "origin/main")
		mergeParent = head
		head = s.runGit(repo.dir, "rev-parse", "HEAD")
	}
	if !c.upToDate {
		s.moveOrigin(repo, "main.txt")
	}
	gateSHA := head
	if c.gateAtOlder {
		gateSHA = older
	}
	switch {
	case c.noGate:
	case c.gateFailed:
		s.saveGate(key, catchUpRepoName, gateSHA, domain.CheckFail)
	default:
		s.saveMergeGate(key, gateSHA, mergeParent)
	}
	marks := strings.NewReplacer(headMark, head, reviewedMark, reviewed, olderMark, older, shortMark, head[:7])
	for name, report := range c.reports {
		s.writeReport(base, name, marks.Replace(report.text()))
	}
	s.Require().NoError(s.newCatchUpStatus(testRegistry()).Move(s.Ctx, key, "implementing"))
	return s.reviewState(key)
}

func (s *StatusTestSuite) assertNotCounted(c catchUpCase) {
	phase, loops := s.moveAfterReview(s.nextKey(), c)
	s.Equal(domain.Phase("implementing"), phase)
	s.Equal(catchUpCap, loops)
}

func (s *StatusTestSuite) assertCountedAndBlocked(c catchUpCase) {
	phase, loops := s.moveAfterReview(s.nextKey(), c)
	s.Equal(domain.Phase("blocked"), phase)
	s.Equal(catchUpCap+1, loops)
}

// assertOnlyFactCounts proves that the one broken fact of each case, and nothing else, makes the move count.
func (s *StatusTestSuite) assertOnlyFactCounts(cases []catchUpCase) {
	for _, tc := range cases {
		s.Run(tc.name, func() {
			s.assertNotCounted(validCatchUp)
			s.assertCountedAndBlocked(tc)
		})
	}
}

// a catch-up merge after a passed review once blocked a run at the review loop cap
func (s *StatusTestSuite) TestCatchUpMergeAfterPassingReviewDoesNotCountAsReviewLoop() {
	s.assertNotCounted(validCatchUp)
}

func (s *StatusTestSuite) TestCatchUpMergeWithTwoChangedReposNeedsOnlyOneBehind() {
	registry := testRegistry()
	registry.Projects[0].Repos = append(registry.Projects[0].Repos, config.Repo{Name: catchUpWebRepo, DefaultBranch: "main"})
	cases := []struct {
		name          string
		webCheckedOut bool
	}{
		{name: "second repo changed, up to date and passed at its HEAD", webCheckedOut: true},
		{name: "second repo never checked out"},
	}
	for _, tc := range cases {
		s.Run(tc.name, func() {
			key := s.nextKey()
			base := s.newReviewRun(key, catchUpCap)
			api := s.newCatchUpRepo(base, catchUpRepoName)
			s.moveOrigin(api, "main.txt")
			apiHead := s.runGit(api.dir, "rev-parse", "HEAD")
			s.saveGate(key, catchUpRepoName, apiHead, domain.CheckPass)
			lines := fmt.Sprintf("%s at %s", catchUpRepoName, apiHead)
			if tc.webCheckedOut {
				web := s.newCatchUpRepo(base, catchUpWebRepo)
				webHead := s.runGit(web.dir, "rev-parse", "HEAD")
				s.saveGate(key, catchUpWebRepo, webHead, domain.CheckPass)
				lines = fmt.Sprintf("%s\n- %s at %s", lines, catchUpWebRepo, webHead)
			}
			s.writeReport(base, "reviewer-1.md", passReport(lines).text())

			s.Require().NoError(s.newCatchUpStatus(registry).Move(s.Ctx, key, "implementing"))

			phase, loops := s.reviewState(key)
			s.Equal(domain.Phase("implementing"), phase)
			s.Equal(catchUpCap, loops)
		})
	}
}

func (s *StatusTestSuite) TestReviewLoopCountsWhenNoRepoIsBehind() {
	s.assertOnlyFactCounts([]catchUpCase{{
		name:     "repo up to date with its default branch",
		upToDate: true,
		reports:  validCatchUp.reports,
	}})
}

func (s *StatusTestSuite) TestCatchUpMergeAcceptsADashedVerdictLine() {
	s.assertNotCounted(catchUpCase{reports: map[string]reviewReport{
		"reviewer-1.md": passReport(fmt.Sprintf("- %s at %s", catchUpRepoName, headMark)),
	}})
}

func (s *StatusTestSuite) TestCatchUpMergeAcceptsAVerdictLineWithATrailingNote() {
	for _, line := range []string{
		fmt.Sprintf("%s at %s: PASS", catchUpRepoName, headMark),
		fmt.Sprintf("%s at %s (tree clean)", catchUpRepoName, headMark),
		fmt.Sprintf("* %s at %s", catchUpRepoName, headMark),
		fmt.Sprintf("- %s at %s: PASS (7 P2 in Follow-ups)", catchUpRepoName, headMark),
	} {
		s.Run(line, func() {
			s.assertNotCounted(catchUpCase{reports: map[string]reviewReport{"reviewer-1.md": passReport(line)}})
		})
	}
}

func (s *StatusTestSuite) TestReviewLoopCountsWhenTheVerdictLineSHAIsNotExactlyHead() {
	s.assertOnlyFactCounts([]catchUpCase{
		{
			name:    "short SHA",
			reports: map[string]reviewReport{"reviewer-1.md": passReport(fmt.Sprintf("%s at %s", catchUpRepoName, shortMark))},
		},
		{
			name:    "longer hex after the SHA",
			reports: map[string]reviewReport{"reviewer-1.md": passReport(fmt.Sprintf("%s at %sf", catchUpRepoName, headMark))},
		},
	})
}

func (s *StatusTestSuite) TestReviewLoopCountsWhenTheNewestReportDoesNotPassAtHead() {
	atHead := fmt.Sprintf("%s at %s", catchUpRepoName, headMark)
	s.assertOnlyFactCounts([]catchUpCase{
		{
			name:    "newest report FAIL over an older PASS at HEAD",
			reports: map[string]reviewReport{"reviewer-1.md": passReport(atHead), "reviewer-2.md": failReport(atHead)},
		},
		{
			name:    "PASS at an older SHA",
			reports: map[string]reviewReport{"reviewer-1.md": passReport(fmt.Sprintf("%s at %s", catchUpRepoName, olderMark))},
		},
		{
			name: "PASS at HEAD with a blocking finding",
			reports: map[string]reviewReport{"reviewer-1.md": {
				status: "done", verdict: "PASS", repoLine: atHead, blocking: blockingFinding,
			}},
		},
		{
			name: "status is not done",
			reports: map[string]reviewReport{"reviewer-1.md": {
				status: "blocked: the gate report is missing", verdict: "PASS", repoLine: atHead, blocking: "none",
			}},
		},
		{
			name:    "PASS names only another repo",
			reports: map[string]reviewReport{"reviewer-1.md": passReport(fmt.Sprintf("%s at %s", catchUpWebRepo, headMark))},
		},
		{
			name: "no review report",
		},
	})
}

func (s *StatusTestSuite) TestReviewLoopCountsWhenTheNewestReportIsASymlinkOrRepeatsASection() {
	cases := []struct {
		name  string
		write func(base, head string)
	}{
		{
			name: "PASS report behind a symlink",
			write: func(base, head string) {
				target := filepath.Join(s.T().TempDir(), "reviewer-1.md")
				report := passReport(fmt.Sprintf("%s at %s", catchUpRepoName, head))
				s.Require().NoError(os.WriteFile(target, []byte(report.text()), 0o644))
				s.Require().NoError(os.Symlink(target, filepath.Join(base, "run", "reviewer-1.md")))
			},
		},
		{
			name: "a second Blocking section says none after a blocking finding",
			write: func(base, head string) {
				report := reviewReport{
					status: "done", verdict: "PASS", repoLine: fmt.Sprintf("%s at %s", catchUpRepoName, head), blocking: blockingFinding,
				}
				s.writeReport(base, "reviewer-1.md", fmt.Sprintf("%s\n### Blocking\n\nnone\n", report.text()))
			},
		},
	}
	for _, tc := range cases {
		s.Run(tc.name, func() {
			s.assertNotCounted(validCatchUp)
			key := s.nextKey()
			base := s.newReviewRun(key, catchUpCap)
			repo := s.newCatchUpRepo(base, catchUpRepoName)
			head := s.runGit(repo.dir, "rev-parse", "HEAD")
			s.moveOrigin(repo, "main.txt")
			s.saveGate(key, catchUpRepoName, head, domain.CheckPass)
			tc.write(base, head)

			s.Require().NoError(s.newCatchUpStatus(testRegistry()).Move(s.Ctx, key, "implementing"))

			phase, loops := s.reviewState(key)
			s.Equal(domain.Phase("blocked"), phase)
			s.Equal(catchUpCap+1, loops)
		})
	}
}

func (s *StatusTestSuite) TestReviewLoopCountsWhenTheGateDidNotPassAtHead() {
	s.assertOnlyFactCounts([]catchUpCase{
		{name: "no gate verdict", noGate: true, reports: validCatchUp.reports},
		{name: "gate failed at HEAD", gateFailed: true, reports: validCatchUp.reports},
		{name: "gate passed at an older SHA", gateAtOlder: true, reports: validCatchUp.reports},
	})
}

func (s *StatusTestSuite) TestCatchUpMergeBehindALightMergeGateNeedsAPassAtTheReviewedCommit() {
	s.assertNotCounted(catchUpCase{lightMerges: 1, reports: map[string]reviewReport{
		"reviewer-1.md": passReport(fmt.Sprintf("%s at %s", catchUpRepoName, reviewedMark)),
	}})
}

func (s *StatusTestSuite) TestCatchUpMergeFollowsEarlierLightMergeGatesToTheReviewedCommit() {
	s.assertNotCounted(catchUpCase{lightMerges: 2, reports: map[string]reviewReport{
		"reviewer-1.md": passReport(fmt.Sprintf("- %s at %s: PASS", catchUpRepoName, reviewedMark)),
	}})
}

func (s *StatusTestSuite) TestReviewLoopCountsWhenTheLightMergeGateHasNoPassAtTheReviewedCommit() {
	valid := catchUpCase{lightMerges: 1, reports: map[string]reviewReport{
		"reviewer-1.md": passReport(fmt.Sprintf("%s at %s", catchUpRepoName, reviewedMark)),
	}}
	for _, tc := range []catchUpCase{
		{
			name:        "PASS at the merge HEAD instead of the reviewed commit",
			lightMerges: 1,
			reports:     map[string]reviewReport{"reviewer-1.md": passReport(fmt.Sprintf("%s at %s", catchUpRepoName, headMark))},
		},
		{
			name:        "FAIL at the reviewed commit",
			lightMerges: 1,
			reports:     map[string]reviewReport{"reviewer-1.md": failReport(fmt.Sprintf("%s at %s", catchUpRepoName, reviewedMark))},
		},
	} {
		s.Run(tc.name, func() {
			s.assertNotCounted(valid)
			s.assertCountedAndBlocked(tc)
		})
	}
}

func (s *StatusTestSuite) TestNewestReviewReportIsChosenByNumber() {
	atHead := fmt.Sprintf("%s at %s", catchUpRepoName, headMark)
	s.assertNotCounted(catchUpCase{reports: map[string]reviewReport{
		"reviewer-9.md":  failReport(atHead),
		"reviewer-10.md": passReport(atHead),
	}})
}

func (s *StatusTestSuite) TestOlderPassingReportDoesNotHideANewerFailure() {
	atHead := fmt.Sprintf("%s at %s", catchUpRepoName, headMark)
	s.assertOnlyFactCounts([]catchUpCase{{
		name:    "report 10 FAIL over report 9 PASS",
		reports: map[string]reviewReport{"reviewer-9.md": passReport(atHead), "reviewer-10.md": failReport(atHead)},
	}})
}

// a newer report without an exact repo line once let an older PASS hide it
func (s *StatusTestSuite) TestOlderPassingReportDoesNotHideANewerReportWithoutAnExactRepoLine() {
	atHead := fmt.Sprintf("%s at %s", catchUpRepoName, headMark)
	newer := func(report reviewReport) map[string]reviewReport {
		return map[string]reviewReport{"reviewer-1.md": passReport(atHead), "reviewer-2.md": report}
	}
	s.assertOnlyFactCounts([]catchUpCase{
		{
			name:    "newer FAIL names the repo in backticks",
			reports: newer(failReport(fmt.Sprintf("`%s` at %s", catchUpRepoName, headMark))),
		},
		{
			name:    "newer FAIL names the repo in bold",
			reports: newer(failReport(fmt.Sprintf("**%s** at %s", catchUpRepoName, headMark))),
		},
		{
			name:    "newer FAIL names the repo after a prefix",
			reports: newer(failReport(fmt.Sprintf("repo %s at %s", catchUpRepoName, headMark))),
		},
		{
			name:    "newer FAIL has no repo line",
			reports: newer(failReport("")),
		},
		{
			name:    "newer blocked report has no verdict",
			reports: newer(reviewReport{status: "blocked: the gate report is missing", blocking: "none"}),
		},
		{
			name:    "newer PASS with a blocking finding has no repo line",
			reports: newer(reviewReport{status: "done", verdict: "PASS", blocking: blockingFinding}),
		},
	})
}

func (s *StatusTestSuite) TestReviewReportWithoutANumberIsIgnored() {
	atHead := fmt.Sprintf("%s at %s", catchUpRepoName, headMark)
	s.assertOnlyFactCounts([]catchUpCase{{
		name:    "PASS in reviewer-final.md over FAIL in reviewer-1.md",
		reports: map[string]reviewReport{"reviewer-1.md": failReport(atHead), "reviewer-final.md": passReport(atHead)},
	}})
}

// moveThroughReviews runs one review round per entry from a run with no review loop: a failed review leads to a fix
// commit, a passed review is followed by an upstream commit, so the next round starts with a catch-up merge.
func (s *StatusTestSuite) moveThroughReviews(key domain.IssueKey, passes []bool) (domain.Phase, int) {
	base := s.newReviewRun(key, 0)
	repo := s.newCatchUpRepo(base, catchUpRepoName)
	uc := s.newCatchUpStatus(testRegistry())
	for i, pass := range passes {
		if i > 0 {
			if passes[i-1] {
				s.runGit(repo.dir, "merge", "--no-edit", "origin/main")
			} else {
				s.commitFile(repo.dir, fmt.Sprintf("fix-%d.txt", i), "fix\n")
			}
			s.Require().NoError(uc.Move(s.Ctx, key, "review"))
		}
		head := s.runGit(repo.dir, "rev-parse", "HEAD")
		s.saveGate(key, catchUpRepoName, head, domain.CheckPass)
		report := failReport(fmt.Sprintf("%s at %s: FAIL", catchUpRepoName, head))
		if pass {
			report = passReport(fmt.Sprintf("%s at %s: PASS", catchUpRepoName, head))
			s.moveOrigin(repo, fmt.Sprintf("main-%d.txt", i))
		}
		s.writeReport(base, fmt.Sprintf("reviewer-%d.md", i+1), report.text())
		s.Require().NoError(uc.Move(s.Ctx, key, "implementing"))
	}
	return s.reviewState(key)
}

func (s *StatusTestSuite) TestCatchUpMergesBetweenFailedReviewsDoNotReachTheCap() {
	phase, loops := s.moveThroughReviews(s.nextKey(), []bool{false, true, false, true})

	s.Equal(domain.Phase("implementing"), phase)
	s.Equal(2, loops)
}

func (s *StatusTestSuite) TestFailedReviewsAfterCatchUpMergesStillReachTheCap() {
	phase, loops := s.moveThroughReviews(s.nextKey(), []bool{false, true, false, true, false, false})

	s.Equal(domain.Phase("blocked"), phase)
	s.Equal(catchUpCap+1, loops)
}

// fails when blocking a run at loop_cap does not enqueue a control-room fault or undoes the block on control-room failure.
func (s *StatusTestSuite) TestLoopCapBlockEnqueuesControlRoomFault() {
	s.Run("enqueues fault with loop details and proof path", func() {
		control := &fakeControlRoom{}
		uc := usecase.NewStatus(usecase.StatusData{
			Registry: testRegistry(),
			LoopCap:  1,
			Linear:   linear.NewClient(s.linear.URL(), "k", nil),
			Slack:    slackpost.NewPoster(s.slack.API()),
			Runs:     s.runs,
			Asks:     s.asks,
			Guard:    s.newAsk(),
			Waker:    s.newWaker(),
			Control:  control,
			Now:      s.Clock.Now,
		})

		s.move(uc, "qa")
		s.move(uc, "implementing")
		s.move(uc, "qa")
		s.move(uc, "implementing")

		s.Equal(domain.Phase("blocked"), s.phase())
		s.Require().Len(control.sent, 1)
		s.Equal("widgets", control.sent[0].project)
		runDir := filepath.Join(s.base, "run")
		want := fmt.Sprintf(
			"autopilot fault %s: gate loop ran 2 times (cap 1) on qa -> implementing and blocked the run; proof: %s; fix: inspect the run log and reports under %s, fix the root cause (service, skill, or run), and run autopilot resume %s (or cancel if unrecoverable)",
			statusRunKey, runDir, runDir, statusRunKey,
		)
		s.Equal(want, control.sent[0].line)
	})

	s.Run("control room send failure does not undo blocked phase", func() {
		key := domain.IssueKey("ACM-99")
		base := s.T().TempDir()
		_, err := s.runs.Create(s.Ctx, domain.Run{
			IssueKey: key, Product: "widgets", ChannelID: statusChannelID,
			RequestTS: "1700003999.000100", ThreadTS: statusThreadTS, Phase: "implementing",
		}, s.Clock.Now())
		s.Require().NoError(err)
		s.Require().NoError(s.runs.SetSession(s.Ctx, key, "sess-99", base, s.Clock.Now()))

		control := &fakeControlRoom{err: errors.New("queue unavailable")}
		uc := usecase.NewStatus(usecase.StatusData{
			Registry: testRegistry(),
			LoopCap:  1,
			Linear:   linear.NewClient(s.linear.URL(), "k", nil),
			Slack:    slackpost.NewPoster(s.slack.API()),
			Runs:     s.runs,
			Asks:     s.asks,
			Guard:    s.newAsk(),
			Waker:    s.newWaker(),
			Control:  control,
			Now:      s.Clock.Now,
		})

		s.Require().NoError(uc.Move(s.Ctx, key, "qa"))
		s.Require().NoError(uc.Move(s.Ctx, key, "implementing"))
		s.Require().NoError(uc.Move(s.Ctx, key, "qa"))
		s.Require().NoError(uc.Move(s.Ctx, key, "implementing"))

		run, err := s.runs.FindByKey(s.Ctx, key)
		s.Require().NoError(err)
		s.Equal(domain.Phase("blocked"), run.Phase)
		s.Len(control.sent, 1)
	})
}
