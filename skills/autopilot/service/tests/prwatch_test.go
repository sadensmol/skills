package tests

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"
	"github.com/pressly/goose/v3"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/db"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	prURL     = "https://github.com/acme/acme-api/pull/7"
	prRepo    = "acme-api"
	pointer   = "PR feedback on " + prURL + ": run the follow-up loop"
	closeVerb = "session\tclose"

	prBranch     = "acm-9-health"
	mergedView   = `"headRefName":"` + prBranch + `","mergeCommit":{"oid":"abc1234def5678"},"reviews":[],"comments":[],"statusCheckRollup":[]`
	branchDelete = "api\t-X\tDELETE\trepos/acme/acme-api/git/refs/heads/" + prBranch + "\n"

	prCreated     = "2026-11-14T04:30:00Z"
	laterThanOpen = "2026-11-14T05:10:00Z"
	muchLater     = "2026-11-14T05:20:00Z"
	beforeOpen    = "2026-11-14T04:00:00Z"

	treeActive    = `{"ok":true,"result":{"windows":[{"workspaces":[{"name":"acme","sessions":[{"id":"sess-1","name":"x","realized":true,"status":"active"}]}]}]}}`
	treeIdle      = `{"ok":true,"result":{"windows":[{"workspaces":[{"name":"acme","sessions":[{"id":"sess-1","name":"x","realized":true,"status":"completed"}]}]}]}}`
	treeUnrealize = `{"ok":true,"result":{"windows":[{"workspaces":[{"name":"acme","sessions":[{"id":"sess-1","name":"x","realized":false}]}]}]}}`
)

type PRWatchTestSuite struct {
	statusBase
	ghDir    string
	agterm   string
	repoRoot string
	registry config.Registry
	verdicts *repository.Verdict
	// tests, when set, is the test stopper of the watch.
	tests usecase.IPRTests
	// waker, when set, replaces the run starter as the waker of the watch.
	waker usecase.IRunWaker
	postDeploy *usecase.PostDeploy
}

// testStops records the tests the watch closes.
type testStops struct {
	repos []string
}

func (t *testStops) CloseFor(_ context.Context, run domain.Run, repo string) (bool, error) {
	t.repos = append(t.repos, fmt.Sprintf("%s/%s", run.IssueKey, repo))
	return true, nil
}

func TestPRWatchTestSuite(t *testing.T) {
	suite.Run(t, new(PRWatchTestSuite))
}

func (s *PRWatchTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.waker = nil
	s.postDeploy = nil
	s.ghDir = s.T().TempDir()
	s.agterm = os.Getenv("FAKE_AGTERM_DIR")
	s.repoRoot = s.T().TempDir()
	s.registry = testRegistry()
	s.verdicts = repository.NewVerdict(s.DB)
	s.writeAgterm("tree.json", treeIdle)
	s.view("OPEN", `"reviews":[],"comments":[],"statusCheckRollup":[]`)
}

func (s *PRWatchTestSuite) writeAgterm(name, body string) {
	s.Require().NoError(os.WriteFile(filepath.Join(s.agterm, name), []byte(body), 0o644))
}

func (s *PRWatchTestSuite) writeGH(name, body string) {
	s.Require().NoError(os.WriteFile(filepath.Join(s.ghDir, name), []byte(body), 0o644))
}

func (s *PRWatchTestSuite) view(state, extra string) {
	s.writeGH("view-7.json", `{"state":"`+state+`","headRefOid":"abc","createdAt":"`+prCreated+`",`+extra+`}`)
}

// gated gives the PR's run a gate PASS at sha, the only head a wanted merge may merge.
func (s *PRWatchTestSuite) gated(sha string) {
	s.Require().NoError(s.verdicts.Save(s.Ctx, domain.Verdict{
		IssueKey: statusRunKey, Repo: prRepo, SHA: sha, Checks: []domain.CheckResult{{Name: "tests", Status: domain.CheckPass}},
	}, s.Clock.Now()))
}

func (s *PRWatchTestSuite) fakeBin(name string) string {
	bin, err := filepath.Abs(filepath.Join("testdata", name))
	s.Require().NoError(err)
	return bin
}

func (s *PRWatchTestSuite) newWatch(ask *usecase.Ask) *usecase.PRWatch {
	return s.newWatchWithTimeout(ask, time.Second)
}

func (s *PRWatchTestSuite) newWatchWithTimeout(ask *usecase.Ask, timeout time.Duration) *usecase.PRWatch {
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	var waker usecase.IRunWaker = s.newWaker()
	if s.waker != nil {
		waker = s.waker
	}
	return usecase.NewPRWatch(usecase.PRWatchData{
		Verdicts:   s.verdicts,
		PostDeploy: s.postDeploy,
		Tests:     s.tests,
		Registry:  s.registry,
		Interval:  5 * time.Minute,
		Linear:    linear.NewClient(s.linear.URL(), "k", nil),
		OwnerID:   statusOwnerID,
		Slack:     slackpost.NewPoster(s.slack.API()),
		Runs:      s.runs,
		Asks:      ask,
		Sessions:  agterm.New(s.fakeBin("fake-agtermctl.sh"), "/tmp/ap-test.sock"),
		Waker:     waker,
		GH:        gh.New(s.fakeBin("fake-gh.sh"), timeout),
		Worktrees: git.New(),
		RepoPath:  func(repo string) string { return filepath.Join(s.repoRoot, repo) },
		Guard:     ask,
		Now:       s.Clock.Now,
	})
}

func (s *PRWatchTestSuite) TestPostDeployIntentIsDurableBeforeTheMergedRunCloses() {
	s.registry.Projects[0].Repos[0].Deploy = config.RepoDeploy{Job: "deploy", Timeout: time.Hour}
	s.registry.Projects[0].Repos[0].PostDeploy = config.RepoPostDeploy{Handoff: "draft-text"}
	dir := s.T().TempDir()
	s.postDeploy = usecase.NewPostDeploy(usecase.PostDeployData{Dir: dir, Registry: s.registry, Now: s.Clock.Now})
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, prRepo, prURL, s.Clock.Now()))
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(s.newAsk()).Tick(s.Ctx))

	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero())
	recovered := usecase.NewPostDeploy(usecase.PostDeployData{Dir: dir, Registry: s.registry, Now: s.Clock.Now})
	events, err := recovered.List()
	s.Require().NoError(err)
	s.Require().Len(events, 1)
	s.False(events[0].Ready, "a merge is not confirmed deployment")
	s.Equal(statusRunKey, events[0].IssueKey)
	s.Equal("draft-text", events[0].Handoff)
}

func (s *PRWatchTestSuite) TestPostDeployPersistenceFailurePreventsSessionClosure() {
	s.registry.Projects[0].Repos[0].Deploy = config.RepoDeploy{Job: "deploy", Timeout: time.Hour}
	s.registry.Projects[0].Repos[0].PostDeploy = config.RepoPostDeploy{Handoff: "draft-text"}
	blocked := filepath.Join(s.T().TempDir(), "not-a-directory")
	s.Require().NoError(os.WriteFile(blocked, []byte("blocked"), 0o600))
	s.postDeploy = usecase.NewPostDeploy(usecase.PostDeployData{Dir: blocked, Registry: s.registry, Now: s.Clock.Now})
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, prRepo, prURL, s.Clock.Now()))
	s.view("MERGED", mergedView)

	err := s.newWatch(s.newAsk()).Tick(s.Ctx)

	s.Require().ErrorContains(err, "before run closure")
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(run.EndedAt.IsZero())
}

func (s *PRWatchTestSuite) newOpen(ask *usecase.Ask) *usecase.PROpen {
	return s.newOpenWith(ask, testRegistry())
}

func (s *PRWatchTestSuite) newOpenWith(ask *usecase.Ask, registry config.Registry) *usecase.PROpen {
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	return usecase.NewPROpen(usecase.PROpenData{
		Registry: registry,
		GH:       gh.New(s.fakeBin("fake-gh.sh"), time.Second),
		OwnerID:  statusOwnerID,
		Slack:    slackpost.NewPoster(s.slack.API()),
		Runs:     s.runs,
		Verdicts: s.verdicts,
		Guard:    ask,
		Now:      s.Clock.Now,
	})
}

func (s *PRWatchTestSuite) openPR(ask *usecase.Ask) {
	s.Require().NoError(s.newOpen(ask).Open(s.Ctx, statusRunKey, prURL))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))
}

func (s *PRWatchTestSuite) agtermLog() string {
	data, err := os.ReadFile(filepath.Join(s.agterm, "argv.log"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	s.Require().NoError(err)
	return string(data)
}

func (s *PRWatchTestSuite) lastPost() string {
	posts := s.slack.Posts()
	s.Require().NotEmpty(posts)
	return posts[len(posts)-1].Text
}

func (s *PRWatchTestSuite) TestReviewCommentTypesOnePointerLineWhenSessionIsNotActive() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("OPEN", `"reviews":[{"state":"COMMENTED","submittedAt":"`+laterThanOpen+`"}],"comments":[],"statusCheckRollup":[]`)

	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))

	s.Equal(1, strings.Count(s.inboxText(), pointer), "the same feedback is pointed at once")
	s.Contains(s.inboxText(), pointer+"; new reviews or comments: 1\n")
	s.NotContains(s.agtermLog(), closeVerb)
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(run.EndedAt.IsZero())
}

func (s *PRWatchTestSuite) TestNewerFeedbackPointsAgain() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("OPEN", `"reviews":[{"state":"COMMENTED","submittedAt":"`+laterThanOpen+`"}],"comments":[],"statusCheckRollup":[]`)
	s.Require().NoError(watch.Tick(s.Ctx))

	s.view("OPEN", `"reviews":[{"state":"COMMENTED","submittedAt":"`+laterThanOpen+`"}],"comments":[{"createdAt":"`+muchLater+`"}],"statusCheckRollup":[]`)
	s.Require().NoError(watch.Tick(s.Ctx))

	s.Equal(2, strings.Count(s.inboxText(), pointer))
}

func (s *PRWatchTestSuite) TestFeedbackWaitsWhileTheRunReworksAndNotForAnActiveSession() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("OPEN", `"reviews":[],"comments":[{"createdAt":"`+laterThanOpen+`"}],"statusCheckRollup":[]`)
	s.writeAgterm("tree.json", treeActive)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "implementing", s.Clock.Now()))

	s.Require().NoError(watch.Tick(s.Ctx))
	s.NotContains(s.inboxText(), pointer)

	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Equal(1, strings.Count(s.inboxText(), pointer))
}

func (s *PRWatchTestSuite) TestFeedbackReachesTheInboxOfASessionWithNoTerminal() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("OPEN", `"reviews":[],"comments":[{"createdAt":"`+laterThanOpen+`"}],"statusCheckRollup":[]`)
	s.writeAgterm("tree.json", treeUnrealize)

	s.Require().NoError(watch.Tick(s.Ctx))

	s.Contains(s.inboxText(), pointer)
}

// recordedLines is a waker that records what it was asked to deliver.
type recordedLines struct {
	lines []string
}

func (r *recordedLines) Deliver(_ context.Context, key domain.IssueKey, line string) error {
	r.lines = append(r.lines, fmt.Sprintf("%s: %s", key, line))
	return nil
}

func (s *PRWatchTestSuite) TestFeedbackForASessionThatIsGoneIsDeliveredOnce() {
	ask := s.newAsk()
	s.openPR(ask)
	waker := &recordedLines{}
	s.waker = waker
	watch := s.newWatch(ask)
	s.view("OPEN", `"reviews":[],"comments":[{"createdAt":"`+laterThanOpen+`"}],"statusCheckRollup":[]`)
	s.writeAgterm("tree.json", treeControlOnly)

	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))

	s.Equal([]string{"ACM-9: " + pointer + "; new reviews or comments: 1"}, waker.lines)
}

func (s *PRWatchTestSuite) TestInlineReviewCommentFromTheApiTypesPointer() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("OPEN", `"reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.writeGH("comments-7.json", `[{"id":1,"created_at":"`+laterThanOpen+`"}]`)

	s.Require().NoError(watch.Tick(s.Ctx))

	s.Equal(1, strings.Count(s.inboxText(), pointer))
	s.Contains(s.ghLog(), "api\t--paginate\trepos/acme/acme-api/pulls/7/comments")
}

func (s *PRWatchTestSuite) ghLog() string {
	data, err := os.ReadFile(filepath.Join(s.ghDir, "argv.log"))
	s.Require().NoError(err)
	return string(data)
}

func (s *PRWatchTestSuite) TestFailedCheckTypesPointerButPassingAndOldOnesDoNot() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("OPEN", `"reviews":[{"state":"APPROVED","submittedAt":"`+laterThanOpen+`"}],"comments":[],"statusCheckRollup":[`+
		`{"conclusion":"SUCCESS","completedAt":"`+laterThanOpen+`"},{"conclusion":"FAILURE","completedAt":"`+beforeOpen+`"}]`)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.NotContains(s.inboxText(), pointer)

	s.view("OPEN", `"reviews":[],"comments":[],"statusCheckRollup":[{"name":"lint","conclusion":"FAILURE","completedAt":"`+laterThanOpen+`"}]`)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Equal(1, strings.Count(s.inboxText(), pointer))
	s.Contains(s.inboxText(), pointer+"; failed checks: lint\n")
}

func (s *PRWatchTestSuite) TestMergedMovesIssueToDoneNotesThreadClosesSessionsAndEndsRun() {
	ask := s.newAsk()
	s.openPR(ask)
	opened, err := ask.Open(s.Ctx, statusRunKey, "Which flag?", nil)
	s.Require().NoError(err)
	s.Require().NotZero(opened.ID)
	s.Require().NoError(os.MkdirAll(filepath.Join(s.base, "run"), 0o755))
	s.Require().NoError(os.WriteFile(filepath.Join(s.base, "run", "items.json"), []byte(`[{"id":"a","label":"First","state":"completed","row_id":"row-1"}]`), 0o644))
	watch := s.newWatch(ask)
	s.view("MERGED", `"reviews":[],"comments":[],"statusCheckRollup":[]`)
	before := len(s.slack.Posts())

	s.Require().NoError(watch.Tick(s.Ctx))

	s.Equal([]string{"st-Blocked", "st-Done"}, s.stateChanges(), "the open ask blocked the issue, the merge sets it done")
	s.Equal([]string{"✅ ACM-9 done. Deploy it by hand: run make release."}, s.texts()[before:], "the merge posts only the done line")
	s.Contains(s.slack.Reactions(), SlackReaction{Method: "add", Name: slackpost.ReactionDone, Channel: statusChannelID, TS: statusThreadTS})
	log := s.agtermLog()
	s.Contains(log, closeVerb+"\t--socket\t/tmp/ap-test.sock\t--target\trow-1")
	s.Contains(log, closeVerb+"\t--socket\t/tmp/ap-test.sock\t--target\tsess-1")
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero())
	s.Equal(domain.Phase("done"), run.Phase)
	_, err = s.asks.FindOpen(s.Ctx, statusRunKey)
	s.True(errors.Is(err, domain.ErrNotFound), "the ask of an ended run is closed")

	posts := len(s.slack.Posts())
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Len(s.slack.Posts(), posts, "an ended run is not watched again")
}

func (s *PRWatchTestSuite) TestMergedDoesNotSetDoneWhenLinearIsAlreadyDone() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.current = "Done"
	s.view("MERGED", `"reviews":[],"comments":[],"statusCheckRollup":[]`)

	s.Require().NoError(watch.Tick(s.Ctx))

	s.Empty(s.stateChanges())
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero())
}

func (s *PRWatchTestSuite) TestClosedEndsRunWithANoteAndLeavesLinearAlone() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("CLOSED", `"reviews":[],"comments":[],"statusCheckRollup":[]`)

	s.Require().NoError(watch.Tick(s.Ctx))

	s.Empty(s.stateChanges())
	s.Equal("🚫 PR closed without a merge: "+prURL, s.lastPost())
	s.Contains(s.agtermLog(), closeVerb)
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero())
	s.Equal(domain.Phase("pr"), run.Phase)
}

func (s *PRWatchTestSuite) TestFailedGHCallLeavesTheRunWatched() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.writeGH("view-fails", "")

	s.Error(watch.Tick(s.Ctx))

	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(run.EndedAt.IsZero())
}

func (s *PRWatchTestSuite) TestPROpenPostsTheManualChecksWithAMention() {
	ask := s.newAsk()
	s.Require().NoError(s.verdicts.Save(s.Ctx, domain.Verdict{
		IssueKey: statusRunKey, Repo: prRepo, SHA: "abc",
		Checks:      []domain.CheckResult{{Name: "tests", Status: domain.CheckPass}},
		Manual:      []string{"AC-3: open the page on a phone"},
		RedReProofs: []string{"re-proof at def changed tests/health_test.go"},
	}, s.Clock.Now()))

	s.openPR(ask)

	s.Equal("<@"+statusOwnerID+"> ✅ PR ready: "+prURL+"\nCheck by hand before you merge:\n• AC-3: open the page on a phone", s.lastPost())
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal(prURL, repos[0].PRURL)
	s.Equal("open", repos[0].Watch.State)
	s.False(repos[0].Watch.CheckedAt.IsZero())
}

func (s *PRWatchTestSuite) TestPROpenWithoutManualChecksIsOnlyTheLinkWithAMentionAndTheButtons() {
	s.Require().NoError(s.verdicts.Save(s.Ctx, domain.Verdict{
		IssueKey: statusRunKey, Repo: prRepo, SHA: "abc",
		Checks:      []domain.CheckResult{{Name: "tests", Status: domain.CheckPass}},
		RedReProofs: []string{"re-proof at def changed tests/health_test.go"},
	}, s.Clock.Now()))

	s.openPR(s.newAsk())

	post := s.slack.Posts()[len(s.slack.Posts())-1]
	s.Equal("<@"+statusOwnerID+"> ✅ PR ready: "+prURL, post.Text)
	s.Contains(post.Blocks, `"action_id":"review-pr"`)
	s.Contains(post.Blocks, `"action_id":"`+slackpost.MergeAction+`"`)
}

func (s *PRWatchTestSuite) TestPROpenOfARepoWithATestAddsATestButtonToItsPage() {
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	registry := testRegistry()
	registry.Projects[0].Repos[0].Test = config.RepoTest{Start: "true", Stop: "true", URL: "http://box.example:18000"}
	ask := s.newAsk()
	open := usecase.NewPROpen(usecase.PROpenData{
		Registry:  registry,
		GH:        gh.New(s.fakeBin("fake-gh.sh"), time.Second),
		OwnerID:   statusOwnerID,
		Slack:     slackpost.NewPoster(s.slack.API()),
		Runs:      s.runs,
		Verdicts:  s.verdicts,
		Guard:     ask,
		TestPages: usecase.NewTestPages("http://box.example:18001/", registry),
		Now:       s.Clock.Now,
	})

	s.Require().NoError(open.Open(s.Ctx, statusRunKey, prURL))

	post := s.slack.Posts()[len(s.slack.Posts())-1]
	s.Contains(post.Blocks, `"action_id":"`+slackpost.TestAction+`"`)
	s.Contains(post.Blocks, `"url":"http://box.example:18001/test/`+string(statusRunKey)+`/`+prRepo+`"`)
}

func (s *PRWatchTestSuite) TestPROpenOfARepoWithoutATestHasNoTestButton() {
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	ask := s.newAsk()
	open := usecase.NewPROpen(usecase.PROpenData{
		Registry:  testRegistry(),
		GH:        gh.New(s.fakeBin("fake-gh.sh"), time.Second),
		OwnerID:   statusOwnerID,
		Slack:     slackpost.NewPoster(s.slack.API()),
		Runs:      s.runs,
		Verdicts:  s.verdicts,
		Guard:     ask,
		TestPages: usecase.NewTestPages("http://box.example:18001", testRegistry()),
		Now:       s.Clock.Now,
	})

	s.Require().NoError(open.Open(s.Ctx, statusRunKey, prURL))

	s.NotContains(s.slack.Posts()[len(s.slack.Posts())-1].Blocks, slackpost.TestAction)
}

func (s *PRWatchTestSuite) TestPROpenWithoutAVerdictStillMentionsTheOwner() {
	s.openPR(s.newAsk())

	s.Equal("<@"+statusOwnerID+"> ✅ PR ready: "+prURL, s.lastPost())
}

func (s *PRWatchTestSuite) TestPROpenProductNotInTheRegistryIsAClearError() {
	err := s.newOpenWith(s.newAsk(), config.Registry{}).Open(s.Ctx, statusRunKey, prURL)

	s.Require().Error(err)
	s.Contains(err.Error(), fmt.Sprintf("product widgets of run %s is not in the workspace registry", statusRunKey))
	s.Empty(s.slack.Posts())
}

func (s *PRWatchTestSuite) TestPROpenRefusesUrlsThatAreNotAPlainPullRequestOfTheProduct() {
	for name, raw := range map[string]string{
		"not a pull request": "https://github.com/acme/acme-api",
		"http":               "http://github.com/acme/acme-api/pull/7",
		"other host":         "https://git.example/acme/acme-api/pull/7",
		"host with port":     "https://github.com:8443/acme/acme-api/pull/7",
		"user info":          "https://u@github.com/acme/acme-api/pull/7",
		"foreign repo":       "https://github.com/acme/other-repo/pull/7",
		"encoded slash":      "https://github.com/acme/acme-api%2Fx/pull/7",
		"encoded question":   "https://github.com/acme/acme-api/pull/7%3Fx",
		"query":              "https://github.com/acme/acme-api/pull/7?x=1",
		"empty query":        "https://github.com/acme/acme-api/pull/7?",
		"fragment":           "https://github.com/acme/acme-api/pull/7#issue",
		"space":              "https://github.com/acme/acme-api/pull/7 --web",
		"extra path":         "https://github.com/acme/acme-api/pull/7/files",
		"signed number":      "https://github.com/acme/acme-api/pull/+7",
	} {
		s.Run(name, func() {
			err := s.newOpen(s.newAsk()).Open(s.Ctx, statusRunKey, raw)
			s.Error(err)
			s.Empty(s.slack.Posts())
			repos, repoErr := s.runs.Repos(s.Ctx, statusRunKey)
			s.Require().NoError(repoErr)
			s.Empty(repos)
		})
	}
}

func (s *PRWatchTestSuite) TestOnlyTheCanonicalUrlIsStoredTypedAndPosted() {
	ask := s.newAsk()
	s.Require().NoError(s.newOpen(ask).Open(s.Ctx, statusRunKey, "https://GitHub.com/acme/acme-api/pull/7/"))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))

	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal(prURL, repos[0].PRURL)
	s.Contains(s.lastPost(), prURL)
	s.view("OPEN", `"reviews":[],"comments":[{"createdAt":"`+laterThanOpen+`"}],"statusCheckRollup":[]`)
	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))
	s.Contains(s.inboxText(), pointer+"; new reviews or comments: 1\n")
	s.Contains(s.ghLog(), "pr\tview\t"+prURL+"\t")
}

func (s *PRWatchTestSuite) TestACheckThatFailedBeforeThePRWasRegisteredStillPoints() {
	ask := s.newAsk()
	s.view("OPEN", `"reviews":[],"comments":[],"statusCheckRollup":[{"conclusion":"FAILURE","completedAt":"2026-11-14T04:45:00Z"}]`)
	s.openPR(ask)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Equal(1, strings.Count(s.inboxText(), pointer))
}

func (s *PRWatchTestSuite) TestAHungGHTimesOutAndTheOtherRunsAreStillWatched() {
	ask := s.newAsk()
	s.openPR(ask)
	const otherKey = domain.IssueKey("ACM-10")
	s.writeGH("view-8.json", `{"state":"OPEN","createdAt":"`+prCreated+`","reviews":[],"comments":[],"statusCheckRollup":[]}`)
	_, err := s.runs.Create(s.Ctx, domain.Run{
		IssueKey: otherKey, Product: "widgets", ChannelID: statusChannelID, RequestTS: "1700002001.000000", ThreadTS: "1700002001.000000", Phase: "pr",
	}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetSession(s.Ctx, otherKey, "sess-2", s.base, s.Clock.Now()))
	s.Require().NoError(s.newOpen(ask).Open(s.Ctx, otherKey, "https://github.com/acme/acme-api/pull/8"))
	s.writeGH("hang-7", "")
	s.writeGH("view-8.json", `{"state":"MERGED","createdAt":"`+prCreated+`","reviews":[],"comments":[],"statusCheckRollup":[]}`)
	watch := s.newWatchWithTimeout(ask, 300*time.Millisecond)

	started := time.Now()
	err = watch.Tick(s.Ctx)

	s.Error(err)
	s.Less(time.Since(started), 10*time.Second)
	other, findErr := s.runs.FindByKey(s.Ctx, otherKey)
	s.Require().NoError(findErr)
	s.False(other.EndedAt.IsZero(), "the run after the hung one is watched")
	hung, findErr := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(findErr)
	s.True(hung.EndedAt.IsZero())
}

func (s *PRWatchTestSuite) TestInlineCommentsArePaginated() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("comments-7.json", `[{"created_at":"`+beforeOpen+`"}][{"created_at":"`+laterThanOpen+`"}]`)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Equal(1, strings.Count(s.inboxText(), pointer), "a comment on the second page counts")
	s.Contains(s.ghLog(), "api\t--paginate\trepos/acme/acme-api/pulls/7/comments")
}

func (s *PRWatchTestSuite) TestManualVerbPostsTheChecklistWithAMention() {
	handler := socket.NewManualHandler(s.newOpen(s.newAsk()))

	resp := handler(s.Ctx, socket.Request{Verb: socket.VerbManual, Key: string(statusRunKey), Body: "- check the dark theme"})

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	text := s.lastPost()
	s.True(strings.HasPrefix(text, "<@"+statusOwnerID+"> "), text)
	s.Contains(text, "- check the dark theme")
}

func (s *PRWatchTestSuite) TestPRVerbRecordsThePR() {
	handler := socket.NewPRHandler(s.newOpen(s.newAsk()))

	resp := handler(s.Ctx, socket.Request{Verb: socket.VerbPR, Key: string(statusRunKey), URL: prURL})

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal(prURL, repos[0].PRURL)
}

func (s *PRWatchTestSuite) TestPRWatch_ClosedPRRemovesTheWorkingReaction() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("CLOSED", `"reviews":[],"comments":[],"statusCheckRollup":[]`)

	s.Require().NoError(watch.Tick(s.Ctx))

	s.Equal([]SlackReaction{{Method: "remove", Name: slackpost.ReactionWorking, Channel: statusChannelID, TS: statusThreadTS}}, s.slack.Reactions())
}

func (s *PRWatchTestSuite) TestPROpen_PostsReviewAndMergeButtons() {
	s.openPR(s.newAsk())

	posts := s.slack.Posts()
	s.Require().NotEmpty(posts)
	blocks := posts[len(posts)-1].Blocks
	s.Contains(blocks, `"url":"`+prURL+`/files"`)
	s.Contains(blocks, `"action_id":"merge-pr"`)
	s.Contains(blocks, `"value":"`+string(statusRunKey)+` `+prURL+`"`)
}

// requireCardRedrawn checks that the only card update redrew the posted card with its text, no buttons and the
// state line.
func (s *PRWatchTestSuite) requireCardRedrawn(card SlackPost, state string) {
	updates := s.slack.Updates()
	s.Require().Len(updates, 1)
	s.Equal(card.TS, updates[0].TS)
	s.Equal(card.Text, updates[0].Text)
	s.NotContains(updates[0].Blocks, `"action_id":"merge-pr"`)
	s.NotContains(updates[0].Blocks, `"url":"`+prURL+`/files"`)
	s.Contains(updates[0].Blocks, `"type":"context"`)
	s.Contains(updates[0].Blocks, `"text":"`+state+`"`)
}

func (s *PRWatchTestSuite) TestPRWatch_MergeOnGitHubRedrawsTheCardAsMerged() {
	ask := s.newAsk()
	s.openPR(ask)
	card := s.slack.Posts()[len(s.slack.Posts())-1]
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.requireCardRedrawn(card, "Merged.")
}

func (s *PRWatchTestSuite) TestPRWatch_ClosedPRRedrawsTheCardAsClosed() {
	ask := s.newAsk()
	s.openPR(ask)
	card := s.slack.Posts()[len(s.slack.Posts())-1]
	s.view("CLOSED", `"reviews":[],"comments":[],"statusCheckRollup":[]`)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.requireCardRedrawn(card, "Closed without a merge.")
}

func (s *PRWatchTestSuite) TestPRWatch_MergeStopsTheTestOfThePR() {
	stops := &testStops{}
	s.tests = stops
	ask := s.newAsk()
	s.openPR(ask)
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Equal([]string{fmt.Sprintf("%s/%s", statusRunKey, prRepo)}, stops.repos)
}

func (s *PRWatchTestSuite) TestPRWatch_OpenPRKeepsItsTest() {
	stops := &testStops{}
	s.tests = stops
	ask := s.newAsk()
	s.openPR(ask)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Empty(stops.repos)
}

func (s *PRWatchTestSuite) TestPRWatch_OpenPRKeepsTheCard() {
	ask := s.newAsk()
	s.openPR(ask)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Empty(s.slack.Updates())
}

func (s *PRWatchTestSuite) git(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	s.Require().NoError(err, string(out))
	return strings.TrimSpace(string(out))
}

// makeWorktree makes the acme-api checkout and the run's worktree of it on prBranch, as a run start does.
func (s *PRWatchTestSuite) makeWorktree() string {
	s.T().Setenv("GIT_AUTHOR_NAME", "t")
	s.T().Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	s.T().Setenv("GIT_COMMITTER_NAME", "t")
	s.T().Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	checkout := filepath.Join(s.repoRoot, prRepo)
	s.Require().NoError(os.MkdirAll(checkout, 0o755))
	s.git(checkout, "init", "-b", "main")
	s.git(checkout, "commit", "--allow-empty", "-m", "first")
	dir := filepath.Join(s.base, prRepo)
	s.git(checkout, "worktree", "add", "-b", prBranch, "--", dir)
	return dir
}

func (s *PRWatchTestSuite) TestPRWatch_MergePostsDoneAndTicksTheRequest() {
	ask := s.newAsk()
	s.openPR(ask)
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Equal("✅ ACM-9 done. Deploy it by hand: run make release.", s.lastPost())
	s.Equal(statusThreadTS, s.slack.Posts()[len(s.slack.Posts())-1].ThreadTS)
	s.Equal([]SlackReaction{
		{Method: "remove", Name: slackpost.ReactionWorking, Channel: statusChannelID, TS: statusThreadTS},
		{Method: "add", Name: slackpost.ReactionDone, Channel: statusChannelID, TS: statusThreadTS},
	}, s.slack.Reactions())
}

func (s *PRWatchTestSuite) TestPRWatch_MergeRemovesWorktreeAndBranches() {
	dir := s.makeWorktree()
	ask := s.newAsk()
	s.openPR(ask)
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.NoDirExists(dir)
	s.Empty(s.git(filepath.Join(s.repoRoot, prRepo), "branch", "--list", prBranch))
	s.Contains(s.ghLog(), branchDelete)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal(domain.Merge{Branch: prBranch, SHA: "abc1234def5678", At: s.Clock.Now()}, repos[0].Merge)
}

func (s *PRWatchTestSuite) TestPRWatch_MergeWithWorktreeFolderGoneStillDeletesTheLocalBranch() {
	dir := s.makeWorktree()
	s.Require().NoError(os.RemoveAll(dir))
	ask := s.newAsk()
	s.openPR(ask)
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Empty(s.git(filepath.Join(s.repoRoot, prRepo), "branch", "--list", prBranch))
	s.NotContains(s.git(filepath.Join(s.repoRoot, prRepo), "worktree", "list", "--porcelain"), dir)
}

func (s *PRWatchTestSuite) TestPRWatch_MergeWithRemoteBranchGoneIsQuiet() {
	for name, stderr := range map[string]string{
		"422": "gh: Reference does not exist (HTTP 422)",
		"404": "gh: Not Found (HTTP 404)",
	} {
		s.Run(name, func() {
			s.writeGH("delete-fails", stderr)
			client := gh.New(s.fakeBin("fake-gh.sh"), time.Second)

			err := client.DeleteBranch(s.Ctx, gh.PRRef{Owner: "acme", Repo: "acme-api", Number: 7}, prBranch)

			s.NoError(err)
		})
	}
	ask := s.newAsk()
	s.openPR(ask)
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Equal("✅ ACM-9 done. Deploy it by hand: run make release.", s.lastPost())
}

func (s *PRWatchTestSuite) TestPRWatch_ClosedPRKeepsTheBranch() {
	dir := s.makeWorktree()
	ask := s.newAsk()
	s.openPR(ask)
	s.view("CLOSED", `"headRefName":"`+prBranch+`","reviews":[],"comments":[],"statusCheckRollup":[]`)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.DirExists(dir)
	s.Equal(prBranch, s.git(filepath.Join(s.repoRoot, prRepo), "branch", "--list", prBranch, "--format=%(refname:short)"))
	s.NotContains(s.ghLog(), "DELETE")
}

func (s *PRWatchTestSuite) TestPRWatch_MergeOfAnAutomaticRepoWaitsForTheDeploy() {
	dir := s.makeWorktree()
	s.registry = deployRegistry(config.RepoDeploy{Job: deployJob, Timeout: time.Hour})
	ask := s.newAsk()
	s.openPR(ask)
	s.view("MERGED", mergedView)
	before := len(s.slack.Posts())

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Len(s.slack.Posts(), before, "no done line before the merge is live")
	s.Empty(s.slack.Reactions(), "the working reaction stays")
	s.Empty(s.stateChanges(), "Linear waits for the deploy")
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero(), "the run leaves the PR watch")
	s.NotEqual(domain.Phase("done"), run.Phase)
	s.Contains(s.agtermLog(), closeVerb)
	s.NoDirExists(dir)
	s.Contains(s.ghLog(), branchDelete)
}

func (s *PRWatchTestSuite) TestPRWatch_MergeOfRepoWithDeployJobIsPending() {
	s.registry = deployRegistry(config.RepoDeploy{Job: deployJob, Timeout: time.Hour})
	ask := s.newAsk()
	s.openPR(ask)
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	pending, err := s.runs.PendingDeploys(s.Ctx)
	s.Require().NoError(err)
	s.Require().Len(pending, 1)
	s.Equal(statusRunKey, pending[0].Run.IssueKey)
	s.Equal(prRepo, pending[0].Repo.Repo)
	s.Equal(domain.Merge{Branch: prBranch, SHA: "abc1234def5678", DeployState: domain.DeployPending, At: s.Clock.Now()}, pending[0].Repo.Merge)
}

func (s *PRWatchTestSuite) TestPRWatch_ManualRepoIsNeverPending() {
	ask := s.newAsk()
	s.openPR(ask)
	s.view("MERGED", mergedView)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	pending, err := s.runs.PendingDeploys(s.Ctx)
	s.Require().NoError(err)
	s.Empty(pending)
}

func (s *PRWatchTestSuite) TestPRWatch_ConflictPointsOncePerHeadCommit() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("OPEN", `"baseRefName":"main","mergeable":"CONFLICTING","reviews":[],"comments":[],"statusCheckRollup":[]`)

	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Equal(1, strings.Count(s.inboxText(), pointer), "the same conflict is pointed at once")
	s.Contains(s.inboxText(), pointer+"; conflict: the PR conflicts with main, merge origin/main and resolve; a catch-up merge needs only the light merge gate\n")

	s.view("OPEN", `"headRefOid":"def","mergeable":"CONFLICTING","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Equal(2, strings.Count(s.inboxText(), pointer), "a new head that still conflicts points again")
}

func (s *PRWatchTestSuite) TestPRWatch_ConflictWaitsWhileTheRunReworks() {
	ask := s.newAsk()
	s.openPR(ask)
	watch := s.newWatch(ask)
	s.view("OPEN", `"mergeable":"CONFLICTING","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.writeAgterm("tree.json", treeActive)
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "implementing", s.Clock.Now()))

	s.Require().NoError(watch.Tick(s.Ctx))
	s.NotContains(s.inboxText(), pointer)

	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Equal(1, strings.Count(s.inboxText(), pointer))
}

func (s *PRWatchTestSuite) TestPRWatch_WantedMergeHappensOnceThePRIsCleanAndGreen() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":false,"allow_squash_merge":true,"allow_rebase_merge":true}`)
	s.gated("def")
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, statusRunKey, prRepo, true, s.Clock.Now()))
	watch := s.newWatch(ask)
	merge := "pr\tmerge\t" + prURL + "\t--squash\t--delete-branch\t--match-head-commit\tdef\n"

	s.view("OPEN", `"mergeable":"CONFLICTING","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.NotContains(s.ghLog(), merge)

	s.view("OPEN", `"headRefOid":"def","mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[{"status":"IN_PROGRESS"}]`)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.NotContains(s.ghLog(), merge, "a pending check holds the merge")

	s.view("OPEN", `"headRefOid":"def","mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}]`)
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Equal(1, strings.Count(s.ghLog(), merge))
}

func (s *PRWatchTestSuite) TestPRWatch_CleanPRWithoutAWantedMergeIsNotMerged() {
	ask := s.newAsk()
	s.openPR(ask)

	s.view("OPEN", `"mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`)
	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.NotContains(s.ghLog(), "pr\tmerge")
}

func (s *PRWatchTestSuite) TestPRWatch_FailedWantedMergeDropsTheWishAndTellsTheThread() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true,"allow_squash_merge":true,"allow_rebase_merge":true}`)
	s.writeGH("merge-fails", "review required")
	s.gated("abc")
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, statusRunKey, prRepo, true, s.Clock.Now()))
	s.view("OPEN", `"mergeable":"MERGEABLE","reviews":[],"comments":[],"statusCheckRollup":[]`)

	s.Require().NoError(s.newWatch(ask).Tick(s.Ctx))

	s.Contains(s.lastPost(), "could not merge "+prURL)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.False(repos[0].MergeWanted)
}

// openAutoMerge opens the PR of a project whose auto merge is on, with the merge of the service.
func (s *PRWatchTestSuite) openAutoMerge(change ...func(*config.Project)) {
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	s.writeGH("repo.json", `{"allow_merge_commit":false,"allow_squash_merge":true,"allow_rebase_merge":true}`)
	registry := testRegistry()
	registry.Projects[0].AutoMerge = true
	for _, c := range change {
		c(&registry.Projects[0])
	}
	ask := s.newAsk()
	poster := slackpost.NewPoster(s.slack.API())
	open := usecase.NewPROpen(usecase.PROpenData{
		Registry: registry,
		GH:       gh.New(s.fakeBin("fake-gh.sh"), time.Second),
		OwnerID:  statusOwnerID,
		Slack:    poster,
		Runs:     s.runs,
		Verdicts: s.verdicts,
		Guard:    ask,
		Merger: usecase.NewPRMerge(usecase.PRMergeData{
			GH: gh.New(s.fakeBin("fake-gh.sh"), time.Second), OwnerID: statusOwnerID, Slack: poster, Runs: s.runs, Now: s.Clock.Now,
		}),
		Now: s.Clock.Now,
	})
	s.Require().NoError(open.Open(s.Ctx, statusRunKey, prURL))
}

func (s *PRWatchTestSuite) TestPROpen_AutoMergeMergesAtOnceWithNoButtons() {
	s.view("OPEN", `"mergeable":"MERGEABLE"`)

	s.openAutoMerge()

	s.Contains(s.ghLog(), "pr\tmerge\t"+prURL+"\t--squash\t--delete-branch\t--match-head-commit\tabc\n")
	post := s.slack.Posts()[len(s.slack.Posts())-1]
	s.Equal("✅ PR ready: "+prURL+"\nAuto merge is on: merging it now.", post.Text)
	s.NotContains(post.Blocks, `"action_id":"`+slackpost.MergeAction+`"`)
	s.NotContains(post.Blocks, `"action_id":"review-pr"`)
}

func (s *PRWatchTestSuite) TestPROpen_AutoMergeWithAutoTestMergesWithNoLine() {
	s.view("OPEN", `"mergeable":"MERGEABLE"`)
	before := len(s.slack.Posts())

	s.openAutoMerge(func(p *config.Project) {
		p.AutoTest = true
		for i := range p.Repos {
			p.Repos[i].Test = config.RepoTest{Start: "make up", Stop: "make down", URL: "http://box.example:18000"}
		}
	})

	s.Contains(s.ghLog(), "pr\tmerge\t"+prURL)
	s.Len(s.slack.Posts(), before)
}

func (s *PRWatchTestSuite) TestPROpen_AutoMergeThatFailsTellsTheThread() {
	s.view("OPEN", `"mergeable":"MERGEABLE"`)
	s.writeGH("merge-fails", "Pull request is not mergeable")

	s.openAutoMerge()

	s.Contains(s.lastPost(), "could not merge "+prURL+": ")
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(repos[0].MergeWanted, "the PR watch tries the merge once more")
}

// failedAutoMerge leaves the merge wish of an auto merge that failed at head abc, and makes the next merge work.
func (s *PRWatchTestSuite) failedAutoMerge() {
	s.view("OPEN", `"mergeable":"UNKNOWN"`)
	s.writeGH("merge-fails", "Pull request is not mergeable")
	s.openAutoMerge()
	s.Require().NoError(os.Remove(filepath.Join(s.ghDir, "merge-fails")))
	s.Require().NoError(os.Remove(filepath.Join(s.ghDir, "argv.log")))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))
	s.gated("abc")
}

func (s *PRWatchTestSuite) autoMergeWatch(autoMerge bool) *usecase.PRWatch {
	s.registry.Projects[0].AutoMerge = autoMerge
	return s.newWatch(s.newAsk())
}

const cleanPR = `"mergeable":"MERGEABLE","statusCheckRollup":[],"comments":[],"reviews":[`

func (s *PRWatchTestSuite) TestPRWatch_FailedAutoMergeIsTriedAgainAtTheSameHead() {
	s.failedAutoMerge()
	s.view("OPEN", cleanPR+`]`)

	s.Require().NoError(s.autoMergeWatch(true).Tick(s.Ctx))

	s.Contains(s.ghLog(), "pr\tmerge\t"+prURL+"\t--squash\t--delete-branch\t--match-head-commit\tabc\n")
}

// fails when a wanted merge merges a head whose latest gate did not pass.
func (s *PRWatchTestSuite) TestPRWatch_WantedMergeNeedsTheGatePassOfItsHead() {
	s.failedAutoMerge()
	s.Require().NoError(s.verdicts.Save(s.Ctx, domain.Verdict{
		IssueKey: statusRunKey, Repo: prRepo, SHA: "abc", Checks: []domain.CheckResult{{Name: "tests", Status: domain.CheckFail}},
	}, s.Clock.Now().Add(time.Second)))
	s.view("OPEN", cleanPR+`]`)

	s.Require().NoError(s.autoMergeWatch(true).Tick(s.Ctx))

	s.NotContains(s.ghLog(), "pr\tmerge")
}

func (s *PRWatchTestSuite) TestPRWatch_FailedAutoMergeDoesNotMergeALaterCommit() {
	s.failedAutoMerge()
	s.view("OPEN", `"headRefOid":"def",`+cleanPR+`]`)

	s.Require().NoError(s.autoMergeWatch(true).Tick(s.Ctx))

	s.NotContains(s.ghLog(), "pr\tmerge")
}

func (s *PRWatchTestSuite) TestPRWatch_FailedAutoMergeStaysOpenOnceAutoMergeIsOff() {
	s.failedAutoMerge()
	s.view("OPEN", cleanPR+`]`)

	s.Require().NoError(s.autoMergeWatch(false).Tick(s.Ctx))

	s.NotContains(s.ghLog(), "pr\tmerge")
}

func (s *PRWatchTestSuite) TestPRWatch_NewFeedbackStopsAWantedMerge() {
	ask := s.newAsk()
	s.openPR(ask)
	s.writeGH("repo.json", `{"allow_merge_commit":true,"allow_squash_merge":true,"allow_rebase_merge":true}`)
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, statusRunKey, prRepo, true, s.Clock.Now()))
	s.view("OPEN", cleanPR+`{"state":"CHANGES_REQUESTED","submittedAt":"`+laterThanOpen+`"}]`)
	watch := s.newWatch(ask)

	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))

	s.NotContains(s.ghLog(), "pr\tmerge")
	s.Equal(1, strings.Count(s.inboxText(), pointer))
	s.Contains(s.lastPost(), "new review feedback")
}

type cardReconciliationSlack struct {
	mu sync.Mutex
	cards map[string]SlackPost
	updates []SlackPost
	reject string
	stale bool
	hang bool
	started chan struct{}
	reads int
	server *httptest.Server
}

func newCardReconciliationSlack(t *testing.T, cards []SlackPost) *cardReconciliationSlack {
	t.Helper()
	f := &cardReconciliationSlack{cards: map[string]SlackPost{}, started: make(chan struct{})}
	for _, card := range cards {
		f.cards[card.TS] = card
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		if f.hang {
			f.reads++
			select {
			case <-f.started:
			default:
				close(f.started)
			}
			<-r.Context().Done()
			return
		}
		switch r.URL.Path {
		case "/api/chat.update":
			if f.reject != "" {
				fmt.Fprintf(w, `{"ok":false,"error":%q}`, f.reject)
				return
			}
			if utf8.RuneCountInString(r.Form.Get("text")) > 4000 {
				fmt.Fprint(w, `{"ok":false,"error":"msg_too_long"}`)
				return
			}
			card, ok := f.cards[r.Form.Get("ts")]
			if !ok || card.Channel != r.Form.Get("channel") {
				fmt.Fprint(w, `{"ok":false,"error":"message_not_found"}`)
				return
			}
			updated := postFrom(r.Form, card.TS)
			updated.ThreadTS = card.ThreadTS
			f.updates = append(f.updates, updated)
			if !f.stale {
				f.cards[card.TS] = updated
			}
			fmt.Fprintf(w, `{"ok":true,"channel":%q,"ts":%q}`, card.Channel, card.TS)
		case "/api/conversations.history", "/api/conversations.replies":
			f.reads++
			card, ok := f.cards[r.Form.Get("latest")]
			if !ok || card.Channel != r.Form.Get("channel") || r.Form.Get("oldest") != card.TS || r.Form.Get("inclusive") != "1" {
				fmt.Fprint(w, `{"ok":true,"messages":[]}`)
				return
			}
			if r.URL.Path == "/api/conversations.replies" && r.Form.Get("ts") != card.ThreadTS {
				fmt.Fprint(w, `{"ok":false,"error":"thread_not_found"}`)
				return
			}
			fmt.Fprintf(w, `{"ok":true,"messages":[{"type":"message","bot_id":"B1","ts":%q,"text":%q,"blocks":%s}]}`, card.TS, card.Text, card.Blocks)
		default:
			t.Errorf("card reconciliation must not call %s", r.URL.Path)
			fmt.Fprint(w, `{"ok":false,"error":"unknown_method"}`)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *cardReconciliationSlack) API() *slack.Client {
	return slack.New("fake-token", slack.OptionAPIURL(fmt.Sprintf("%s/api/", f.server.URL)))
}

func (s *PRWatchTestSuite) reconciliation(ask *usecase.Ask, fake *cardReconciliationSlack) *usecase.CardReconciliation {
	return usecase.NewCardReconciliation(usecase.CardReconciliationData{
		Runs: s.runs, Slack: slackpost.NewPoster(fake.API()), GH: gh.New(s.fakeBin("fake-gh.sh"), time.Second), Guard: ask, Now: s.Clock.Now,
	})
}

func (s *PRWatchTestSuite) endedCards() *cardReconciliationSlack {
	poster := slackpost.NewPoster(s.slack.API())
	const acceptance = "\n• Manual case: Open the reference page. Check happy, negative, and edge cases. Keep 👩‍💻 界 <section> & literal examples."
	text := strings.Repeat(acceptance, 100)
	cardTS, err := poster.PRCard(s.Ctx, statusChannelID, statusThreadTS, slackpost.PRCard{
		IssueKey: string(statusRunKey), Repo: prRepo, PRURL: prURL, UserID: statusOwnerID, Text: text, TestURL: "https://test.example/preview",
	})
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, prRepo, prURL, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRCard(s.Ctx, statusRunKey, prRepo, domain.PRCard{TS: cardTS, Text: text}, s.Clock.Now()))
	runTS, err := poster.Card(s.Ctx, statusChannelID, statusThreadTS, slackpost.Card{IssueKey: string(statusRunKey), Title: "Review the reference page"})
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetCardTS(s.Ctx, statusRunKey, runTS, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "done", s.Clock.Now()))
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	s.view("MERGED", mergedView)
	return newCardReconciliationSlack(s.T(), s.slack.Posts())
}

func (s *PRWatchTestSuite) TestEndedCards_ReconcileFromNativeReadbackWithoutMutatingTheRunOrApprovals() {
	fake := s.endedCards()
	before, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().NoError(s.verdicts.Save(s.Ctx, domain.Verdict{IssueKey: statusRunKey, Repo: prRepo, SHA: "approved-head"}, s.Clock.Now()))
	verdict, err := s.verdicts.Latest(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	linearRequests := len(s.linear.Requests())
	ask := s.newAsk()
	handler := socket.NewCardReconciliationHandler(s.reconciliation(ask, fake))

	for range 2 {
		response := handler(s.Ctx, socket.Request{Verb: socket.VerbCardsReconcile, Key: string(statusRunKey)})
		s.Require().Equal(socket.CodeOK, response.Code, response.Error)
		s.Contains(response.Output, "2 cards; readback verified final states, zero action buttons, and complete retained text")
	}

	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Empty(keys)
	after, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(before, after)
	afterRepos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(repos, afterRepos)
	afterVerdict, err := s.verdicts.Latest(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal(verdict, afterVerdict)
	s.Len(s.linear.Requests(), linearRequests)
	s.NotContains(s.ghLog(), "pr\tmerge")
	fake.mu.Lock()
	defer fake.mu.Unlock()
	s.Len(fake.updates, 4)
	s.Equal(8, fake.reads)
	for _, update := range fake.updates {
		s.NotContains(update.Blocks, `"type":"actions"`)
		s.NotContains(update.Blocks, `"type":"button"`)
		s.LessOrEqual(utf8.RuneCountInString(update.Text), 4000)
	}
	var original, updated []map[string]any
	s.Require().NoError(json.Unmarshal([]byte(s.slack.Posts()[0].Blocks), &original))
	s.Require().NoError(json.Unmarshal([]byte(fake.updates[1].Blocks), &updated))
	var beforeText, afterText strings.Builder
	for _, block := range original {
		if block["type"] == "section" {
			beforeText.WriteString(block["text"].(map[string]any)["text"].(string))
		}
	}
	for _, block := range updated {
		if block["type"] == "section" {
			afterText.WriteString(block["text"].(map[string]any)["text"].(string))
		}
	}
	s.Equal(beforeText.String(), afterText.String())
	s.Contains(fake.updates[1].Blocks, `"text":"Merged."`)
}

func (s *PRWatchTestSuite) TestEndedCards_FailedUpdateRemainsDurableAcrossReconstructionAndPRWatchTicks() {
	fake := s.endedCards()
	fake.reject = "ratelimited"
	ask := s.newAsk()
	watch := usecase.NewPRWatch(usecase.PRWatchData{
		Runs: s.runs, Cards: s.reconciliation(ask, fake),
	})

	s.Error(watch.Tick(s.Ctx))
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{statusRunKey}, keys)
	s.Require().NoError(s.DB.Close())
	reopened, err := repository.Open(s.Ctx, s.DBPath)
	s.Require().NoError(err)
	s.DB = reopened
	s.runs = repository.NewRun(reopened)
	fake.mu.Lock()
	fake.reject = ""
	fake.mu.Unlock()
	watch = usecase.NewPRWatch(usecase.PRWatchData{Runs: s.runs, Cards: s.reconciliation(ask, fake)})
	s.Require().NoError(watch.Tick(s.Ctx))
	s.Require().NoError(watch.Tick(s.Ctx))

	fake.mu.Lock()
	defer fake.mu.Unlock()
	s.Len(fake.updates, 2, "the receipt prevents repeated automatic updates")
	s.Equal(6, fake.reads)
}

func (s *PRWatchTestSuite) TestEndedCards_PendingReconciliationClosesAConfirmedPRCardOnce() {
	// a closed PR card was rewritten on every PR watch tick while the run card failed to close
	fake := s.endedCards()
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	fake.mu.Lock()
	delete(fake.cards, run.CardTS)
	fake.mu.Unlock()
	watch := usecase.NewPRWatch(usecase.PRWatchData{Runs: s.runs, Cards: s.reconciliation(s.newAsk(), fake)})

	for range 3 {
		s.Error(watch.Tick(s.Ctx))
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	s.Require().Len(fake.updates, 1)
	s.Equal(repos[0].PRCard.TS, fake.updates[0].TS)
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{statusRunKey}, keys)
}

func (s *PRWatchTestSuite) TestEndedCards_StaleReadbackRefusesAReceiptAndRemainsRetryable() {
	fake := s.endedCards()
	fake.stale = true
	cards := s.reconciliation(s.newAsk(), fake)

	_, err := cards.Reconcile(s.Ctx, statusRunKey)
	s.ErrorContains(err, "readback")
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{statusRunKey}, keys)
	fake.mu.Lock()
	fake.stale = false
	fake.mu.Unlock()
	_, err = cards.Reconcile(s.Ctx, statusRunKey)
	s.Require().NoError(err)
}

func (s *PRWatchTestSuite) TestEndedCards_FailedExplicitReconciliationInvalidatesThePreviousReceipt() {
	fake := s.endedCards()
	cards := s.reconciliation(s.newAsk(), fake)
	_, err := cards.Reconcile(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	fake.mu.Lock()
	fake.reject = "ratelimited"
	fake.mu.Unlock()

	_, err = cards.Reconcile(s.Ctx, statusRunKey)

	s.Require().Error(err)
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{statusRunKey}, keys)
}

func (s *PRWatchTestSuite) TestEndedCards_OpenPRStaysFailClosedAndActiveRunRefusesRepair() {
	fake := s.endedCards()
	s.view("OPEN", `"reviews":[],"comments":[],"statusCheckRollup":[]`)
	cards := s.reconciliation(s.newAsk(), fake)
	_, err := cards.Reconcile(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	fake.mu.Lock()
	s.Contains(fake.updates[1].Blocks, `"text":"Run ended. PR remains open."`)
	s.NotContains(fake.updates[1].Blocks, `"type":"actions"`)
	fake.mu.Unlock()
	s.Require().NoError(s.runs.Reopen(s.Ctx, statusRunKey, "planning", s.Clock.Now()))

	_, err = cards.Reconcile(s.Ctx, statusRunKey)

	s.ErrorContains(err, "requires an ended run")
}

func (s *PRWatchTestSuite) TestEndedCards_GitHubFailureStillClosesActionsButKeepsReconciliationPending() {
	fake := s.endedCards()
	s.writeGH("view-fails", "unavailable")
	cards := s.reconciliation(s.newAsk(), fake)

	_, err := cards.Reconcile(s.Ctx, statusRunKey)

	s.ErrorContains(err, "verify the PR state")
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{statusRunKey}, keys)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	s.Require().Len(fake.updates, 2)
	s.Contains(fake.updates[1].Blocks, `"text":"Run ended. PR state unverified."`)
	s.NotContains(fake.updates[1].Blocks, `"type":"actions"`)
}

func (s *PRWatchTestSuite) TestEndedCards_MigratedHistoricalCardsStayUnknownUntilExplicitlyRequested() {
	fake := s.endedCards()
	before, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	path := filepath.Join(s.T().TempDir(), repository.DBFileName)
	legacyDB, err := sql.Open("sqlite", path)
	s.Require().NoError(err)
	migrations, err := fs.Sub(db.Migrations, "migrations")
	s.Require().NoError(err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, legacyDB, migrations)
	s.Require().NoError(err)
	_, err = provider.UpTo(s.Ctx, 18)
	s.Require().NoError(err)
	stamp := s.Clock.Now().UTC().Format(time.RFC3339)
	_, err = legacyDB.ExecContext(s.Ctx, `INSERT INTO run
		(issue_key, product, channel_id, request_ts, thread_ts, card_ts, session_id, worktree_base,
		phase, previous_phase, created_at, updated_at, ended_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		before.IssueKey, before.Product, before.ChannelID, before.RequestTS, before.ThreadTS,
		before.CardTS, before.SessionID, before.WorktreeBase, before.Phase, before.PreviousPhase,
		stamp, stamp, before.EndedAt.Format(time.RFC3339))
	s.Require().NoError(err)
	_, err = legacyDB.ExecContext(s.Ctx, `INSERT INTO run_repo
		(issue_key, repo, pr_url, pr_card_ts, pr_card_text, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		statusRunKey, prRepo, prURL, repos[0].PRCard.TS, repos[0].PRCard.Text, stamp, stamp)
	s.Require().NoError(err)
	s.Require().NoError(legacyDB.Close())
	s.Require().NoError(s.DB.Close())
	s.DB, err = repository.Open(s.Ctx, path)
	s.Require().NoError(err)
	s.runs = repository.NewRun(s.DB)
	cards := s.reconciliation(s.newAsk(), fake)
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))

	s.Require().NoError(cards.Tick(s.Ctx))

	fake.mu.Lock()
	s.Zero(fake.reads)
	s.Zero(len(fake.updates))
	fake.mu.Unlock()
	s.NoFileExists(filepath.Join(s.ghDir, "argv.log"))
	var receipt, requested sql.NullString
	s.Require().NoError(s.DB.QueryRowContext(s.Ctx, `SELECT cards_reconciled_at, cards_reconciliation_requested_at FROM run WHERE issue_key = ?`, statusRunKey).Scan(&receipt, &requested))
	s.False(receipt.Valid, "unknown historical cards must not get a false readback receipt")
	s.False(requested.Valid, "migration and repeated End calls must not schedule historical cards")
	_, err = cards.Reconcile(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	fake.mu.Lock()
	s.Equal(2, len(fake.updates))
	fake.mu.Unlock()
}

func (s *PRWatchTestSuite) TestEndedCards_AutomaticReconciliationUsesABoundedBatch() {
	fake := s.endedCards()
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	for _, key := range []domain.IssueKey{"ACM-10", "ACM-11"} {
		_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: key, ChannelID: run.ChannelID, ThreadTS: run.ThreadTS,
			RequestTS: string(key), CardTS: run.CardTS, Phase: "done"}, s.Clock.Now())
		s.Require().NoError(err)
		s.Require().NoError(s.runs.End(s.Ctx, key, s.Clock.Now()))
	}
	cards := s.reconciliation(s.newAsk(), fake)

	s.Require().NoError(cards.Tick(s.Ctx))

	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Len(keys, 1)
	fake.mu.Lock()
	s.LessOrEqual(len(fake.updates), 3, "two repairs cannot redraw all three runs")
	fake.mu.Unlock()
	s.Require().NoError(cards.Tick(s.Ctx))
	keys, err = s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Empty(keys)
}

func (s *PRWatchTestSuite) TestEndedCards_HungSlackRepairHasADeadlineAfterCurrentPRsWereWatched() {
	fake := s.endedCards()
	fake.hang = true
	const activeKey = domain.IssueKey("ACM-12")
	const activePR = "https://github.com/acme/acme-api/pull/8"
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: activeKey, Product: "widgets", ChannelID: statusChannelID,
		ThreadTS: statusThreadTS, RequestTS: "1700003000.000001", Phase: "pr"}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetPR(s.Ctx, activeKey, prRepo, activePR, s.Clock.Now()))
	s.writeGH("view-8.json", `{"state":"OPEN","createdAt":"2026-11-14T04:30:00Z"}`)
	ask := s.newAsk()
	cards := usecase.NewCardReconciliation(usecase.CardReconciliationData{
		Runs: s.runs, Slack: slackpost.NewPoster(fake.API()), GH: gh.New(s.fakeBin("fake-gh.sh"), time.Second),
		Guard: ask, Now: s.Clock.Now, RepairTimeout: 100 * time.Millisecond,
	})
	watchWithCards := usecase.NewPRWatch(usecase.PRWatchData{
		Runs: s.runs, GH: gh.New(s.fakeBin("fake-gh.sh"), time.Second), Cards: cards, Now: s.Clock.Now,
	})
	done := make(chan error, 1)
	go func() { done <- watchWithCards.Tick(s.Ctx) }()

	select {
	case <-fake.started:
	case <-time.After(2 * time.Second):
		s.FailNow("the pending repair never reached Slack")
	}
	s.Contains(s.ghLog(), fmt.Sprintf("pr\tview\t%s", activePR))
	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		s.FailNow("the hung Slack repair blocked the PR watch")
	}
	s.ErrorIs(err, context.DeadlineExceeded)
	s.NoError(s.Ctx.Err())
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{statusRunKey}, keys)
	fake.mu.Lock()
	fake.hang = false
	fake.mu.Unlock()
	s.Require().NoError(s.reconciliation(ask, fake).Tick(s.Ctx))
}

func (s *PRWatchTestSuite) TestEndedCards_HungGitHubRepairKeepsItsPendingRetry() {
	fake := s.endedCards()
	s.writeGH("hang-7", "")
	ask := s.newAsk()
	cards := usecase.NewCardReconciliation(usecase.CardReconciliationData{
		Runs: s.runs, Slack: slackpost.NewPoster(fake.API()), GH: gh.New(s.fakeBin("fake-gh.sh"), 30*time.Second),
		Guard: ask, Now: s.Clock.Now, RepairTimeout: 100 * time.Millisecond,
	})
	done := make(chan error, 1)
	go func() { done <- cards.Tick(s.Ctx) }()

	select {
	case err := <-done:
		s.Require().Error(err)
	case <-time.After(2 * time.Second):
		s.FailNow("the hung GitHub repair exceeded its deadline")
	}
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{statusRunKey}, keys)
	s.Require().NoError(os.Remove(filepath.Join(s.ghDir, "hang-7")))
	s.Require().NoError(s.reconciliation(ask, fake).Tick(s.Ctx))
}

func (s *PRWatchTestSuite) TestEndedCards_BusyRunDoesNotBlockReconciliationAndRemainsPending() {
	fake := s.endedCards()
	ask := s.newAsk()
	cards := s.reconciliation(ask, fake)
	unlock := ask.LockRun(statusRunKey)

	_, err := cards.Reconcile(s.Ctx, statusRunKey)

	unlock()
	s.Require().ErrorContains(err, "busy")
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{statusRunKey}, keys)
	fake.mu.Lock()
	s.Zero(fake.reads)
	fake.mu.Unlock()
	s.Require().NoError(cards.Tick(s.Ctx))
}

func (s *PRWatchTestSuite) TestEndedCards_FailedBatchStaysPendingAndRotatesBehindOlderRequests() {
	fake := s.endedCards()
	fake.reject = "ratelimited"
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	for _, key := range []domain.IssueKey{"ACM-10", "ACM-11"} {
		_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: key, ChannelID: run.ChannelID, ThreadTS: run.ThreadTS,
			RequestTS: string(key), CardTS: run.CardTS, Phase: "done"}, s.Clock.Now())
		s.Require().NoError(err)
		s.Require().NoError(s.runs.End(s.Ctx, key, s.Clock.Now()))
	}
	cards := s.reconciliation(s.newAsk(), fake)
	s.Clock.Advance(time.Second)

	s.Error(cards.Tick(s.Ctx))

	fake.mu.Lock()
	s.Equal(2, fake.reads, "a failed batch must attempt only two runs")
	fake.reject = ""
	fake.mu.Unlock()
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Require().Len(keys, 2)
	s.Equal(statusRunKey, keys[0], "failed attempts must not starve an older unattempted request")
	s.Require().NoError(cards.Tick(s.Ctx))
	s.Require().NoError(cards.Tick(s.Ctx))
	keys, err = s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Empty(keys)
}
