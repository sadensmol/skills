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
	"github.com/sadensmol/autopilot/internal/transcript"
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

func (s *StatusTestSuite) initCatchUpRepo(base, repoName string, originMoved bool) string {
	origin := filepath.Join(s.T().TempDir(), repoName+".git")
	s.Require().NoError(os.MkdirAll(origin, 0o755))
	s.runGit(origin, "init", "--bare", "-b", "main")

	seed := filepath.Join(s.T().TempDir(), "seed")
	s.Require().NoError(os.MkdirAll(seed, 0o755))
	s.runGit(seed, "init", "-b", "main")
	s.runGit(seed, "remote", "add", "origin", origin)
	s.Require().NoError(os.WriteFile(filepath.Join(seed, "a.txt"), []byte("base\n"), 0o644))
	s.runGit(seed, "add", "a.txt")
	s.runGit(seed, "commit", "-m", "base")
	s.runGit(seed, "push", "-u", "origin", "main")

	worktree := filepath.Join(base, repoName)
	s.runGit(s.T().TempDir(), "clone", "-b", "main", origin, worktree)
	s.runGit(worktree, "checkout", "-b", "feat/acm-9")
	s.Require().NoError(os.WriteFile(filepath.Join(worktree, "feat.txt"), []byte("feature\n"), 0o644))
	s.runGit(worktree, "add", "feat.txt")
	s.runGit(worktree, "commit", "-m", "feature")
	headSHA := s.runGit(worktree, "rev-parse", "HEAD")

	if originMoved {
		s.Require().NoError(os.WriteFile(filepath.Join(seed, "main.txt"), []byte("upstream\n"), 0o644))
		s.runGit(seed, "add", "main.txt")
		s.runGit(seed, "commit", "-m", "upstream main")
		s.runGit(seed, "push", "origin", "main")
		s.runGit(worktree, "fetch", "origin", "main")
	}
	return headSHA
}

// fails when a verified catch-up merge after passing review still consumes the review loop cap, or when an unverified or up-to-date branch skips it.
func (s *StatusTestSuite) TestCatchUpMergeAfterPassingReviewDoesNotCountAsReviewLoop() {
	const repoName = "acme-api"

	cases := []struct {
		name        string
		key         domain.IssueKey
		originMoved bool
		reviewPass  bool
		lightMerge  bool
		wantPhase   domain.Phase
		wantLoops   int
	}{
		{
			name:        "light merge gate at HEAD with reviewer PASS at its gated parent skips review loop",
			key:         "ACM-94",
			originMoved: true,
			reviewPass:  true,
			lightMerge:  true,
			wantPhase:   "implementing",
			wantLoops:   1,
		},
		{
			name:        "light merge gate at HEAD without reviewer PASS at its gated parent still counts and blocks",
			key:         "ACM-95",
			originMoved: true,
			lightMerge:  true,
			wantPhase:   "blocked",
			wantLoops:   2,
		},
		{
			name:        "verified PASS and behind origin/main skips review loop even at cap",
			key:         "ACM-91",
			originMoved: true,
			reviewPass:  true,
			wantPhase:   "implementing",
			wantLoops:   1,
		},
		{
			name:        "failed review while behind origin/main still counts and blocks",
			key:         "ACM-92",
			originMoved: true,
			reviewPass:  false,
			wantPhase:   "blocked",
			wantLoops:   2,
		},
		{
			name:        "verified PASS already up to date with origin/main still counts and blocks",
			key:         "ACM-93",
			originMoved: false,
			reviewPass:  true,
			wantPhase:   "blocked",
			wantLoops:   2,
		},
	}

	verdicts := repository.NewVerdict(s.DB)
	for _, tc := range cases {
		s.Run(tc.name, func() {
			base := s.T().TempDir()
			_, err := s.runs.Create(s.Ctx, domain.Run{
				IssueKey: tc.key, Product: "widgets", ChannelID: statusChannelID,
				RequestTS: fmt.Sprintf("1700003000.%s", tc.key), ThreadTS: statusThreadTS, Phase: "implementing",
			}, s.Clock.Now())
			s.Require().NoError(err)
			s.Require().NoError(s.runs.SetSession(s.Ctx, tc.key, "sess-catchup", base, s.Clock.Now()))

			headSHA := s.initCatchUpRepo(base, repoName, tc.originMoved)
			reviewedSHA := headSHA
			light := domain.Verdict{IssueKey: tc.key, Repo: repoName, SHA: headSHA, Checks: []domain.CheckResult{{Name: "test", Status: domain.CheckPass}}}
			if tc.lightMerge {
				reviewedSHA = strings.Repeat("a", 40)
				light.MergeParent = reviewedSHA
				s.Require().NoError(verdicts.Save(s.Ctx, domain.Verdict{
					IssueKey: tc.key, Repo: repoName, SHA: reviewedSHA, Checks: []domain.CheckResult{{Name: "test", Status: domain.CheckPass}},
				}, s.Clock.Now()))
			}
			s.Require().NoError(verdicts.Save(s.Ctx, light, s.Clock.Now()))

			runDir := filepath.Join(base, "run")
			s.Require().NoError(os.MkdirAll(runDir, 0o755))
			reportPath := filepath.Join(runDir, "reviewer-1.md")
			s.Require().NoError(os.WriteFile(reportPath, []byte("### Status\ndone\n"), 0o644))

			reviewCheck := func(_ context.Context, d transcript.ReviewData) (domain.NativeAudit, error) {
				if tc.reviewPass && d.Verdict == "PASS" && d.Repo == repoName && d.SHA == reviewedSHA && d.Report == reportPath {
					return domain.NativeAudit{Report: d.Report}, nil
				}
				return domain.NativeAudit{}, errors.New("review did not pass")
			}

			uc := usecase.NewStatus(usecase.StatusData{
				Registry: testRegistry(),
				LoopCap:  1,
				Linear:   linear.NewClient(s.linear.URL(), "k", nil),
				Slack:    slackpost.NewPoster(s.slack.API()),
				Runs:     s.runs,
				Asks:     s.asks,
				Guard:    s.newAsk(),
				Waker:    s.newWaker(),
				Verdicts: verdicts,
				Review:   reviewCheck,
				Git:      git.New(),
				Now:      s.Clock.Now,
			})

			// first review loop reaches cap=1
			s.Require().NoError(uc.Move(s.Ctx, tc.key, "review"))
			_, err = s.runs.IncLoop(s.Ctx, tc.key, domain.LoopReview, s.Clock.Now())
			s.Require().NoError(err)

			s.Require().NoError(uc.Move(s.Ctx, tc.key, "implementing"))

			run, err := s.runs.FindByKey(s.Ctx, tc.key)
			s.Require().NoError(err)
			s.Equal(tc.wantPhase, run.Phase)
			loops, err := s.runs.Loops(s.Ctx, tc.key)
			s.Require().NoError(err)
			s.Equal(tc.wantLoops, loops[domain.LoopReview])
		})
	}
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
