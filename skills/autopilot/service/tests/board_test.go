package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/suite"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/shell"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	boardCommandTS = "1700003000.000100"
	boardWorkspace = "acme"
	boardTestTS    = "1700002500.000100"
	boardTitle     = "Add a health endpoint"
)

type BoardTestSuite struct {
	statusBase
	slots string
	ghDir string
	// testDir is the checkout of the running test; its stop writes stopped there.
	testDir string
}

func TestBoardTestSuite(t *testing.T) {
	suite.Run(t, new(BoardTestSuite))
}

func (s *BoardTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.slots = s.T().TempDir()
	s.testDir = s.T().TempDir()
	s.ghDir = s.T().TempDir()
	s.T().Setenv("FAKE_GH_DIR", s.ghDir)
	s.Require().NoError(os.WriteFile(filepath.Join(s.ghDir, "repo.json"),
		[]byte(`{"allow_merge_commit":true,"allow_squash_merge":true,"allow_rebase_merge":true}`), 0o644))
}

func (s *BoardTestSuite) newBoard() *usecase.Board {
	bin, err := filepath.Abs(filepath.Join("testdata", "fake-gh.sh"))
	s.Require().NoError(err)
	poster := slackpost.NewPoster(s.slack.API())
	tests := usecase.NewPRTest(usecase.PRTestData{
		Workspace: boardWorkspace,
		Registry:  testRegistry(),
		Shell:     shell.New(),
		Slots:     testslot.New(s.slots),
		Slack:     poster,
		OwnerID:   statusOwnerID,
		Runs:      s.runs,
		Background: s.Ctx,
		Now:       s.Clock.Now,
	})
	return usecase.NewBoard(usecase.BoardData{
		Linear: linear.NewClient(s.linear.URL(), "k", nil),
		Slack:  poster,
		Runs:   s.runs,
		Waits:  repository.NewWait(s.DB),
		Asks:   s.asks,
		Tests:  tests,
		Merger: usecase.NewPRMerge(usecase.PRMergeData{
			GH:      gh.New(bin, time.Second),
			OwnerID: statusOwnerID,
			Slack:   poster,
			Runs:    s.runs,
			Now:     s.Clock.Now,
		}),
		Now: s.Clock.Now,
	})
}

// show posts the board of the project channel and returns it.
func (s *BoardTestSuite) show(b *usecase.Board) SlackPost {
	before := len(s.slack.Posts())
	m := controllerslack.Message{ChannelID: statusChannelID, UserID: statusOwnerID, Text: "status", TS: boardCommandTS}
	s.Require().NoError(b.Show(s.Ctx, m, testRegistry().Projects[0]))
	posts := s.slack.Posts()
	s.Require().Len(posts, before+1)
	board := posts[len(posts)-1]
	s.Equal(boardCommandTS, board.ThreadTS)
	return board
}

// row is a row of a posted board as Slack sends it back with a click.
func (s *BoardTestSuite) row(board SlackPost, blockID string) slackpost.BoardRow {
	var blocks slack.Blocks
	s.Require().NoError(json.Unmarshal([]byte(board.Blocks), &blocks))
	return slackpost.BoardRow{ChannelID: board.Channel, TS: board.TS, ThreadTS: board.ThreadTS, Text: board.Text,
		Blocks: blocks.BlockSet, BlockID: blockID}
}

// holdSlot makes the device run a test of this workspace, started 25 minutes ago.
func (s *BoardTestSuite) holdSlot(slot domain.TestSlot) {
	slot.Dir = s.testDir
	slot.Stop = "touch stopped"
	slot.At = s.Clock.Now().Add(-25 * time.Minute)
	_, claimed, err := testslot.New(s.slots).Claim(slot)
	s.Require().NoError(err)
	s.Require().True(claimed)
}

func (s *BoardTestSuite) openPR() {
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, prRepo, prURL, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRCard(s.Ctx, statusRunKey, prRepo, domain.PRCard{TS: prCardTS, Text: prCardText}, s.Clock.Now()))
}

func (s *BoardTestSuite) TestShow_RunWithoutPRIsInProgressWithTitlePhaseAndThreadLink() {
	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "In progress")
	s.Contains(board.Blocks, string(statusRunKey))
	s.Contains(board.Blocks, boardTitle)
	s.Contains(board.Blocks, "implementing")
	s.Contains(board.Blocks, "https://slack.example/archives/"+statusChannelID+"/p1700002000001000")
	s.NotContains(board.Blocks, "Ready to merge")
	s.NotContains(board.Blocks, slackpost.BoardMergeAction)
	s.Contains(board.Text, "1 in progress")
}

func (s *BoardTestSuite) TestShow_OpenPRIsReadyToMergeWithAMergeButton() {
	s.openPR()
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "Ready to merge")
	s.Contains(board.Blocks, `"action_id":"`+slackpost.BoardMergeAction+`"`)
	s.Contains(board.Blocks, `"value":"`+string(statusRunKey)+` `+prURL+`"`)
	s.Contains(board.Blocks, prRepo)
	s.NotContains(board.Blocks, "rework")
	s.NotContains(board.Blocks, "In progress")
}

func (s *BoardTestSuite) TestShow_OpenPRInReworkIsInProgressNotReadyToMerge() {
	s.openPR()

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "In progress")
	s.NotContains(board.Blocks, "Ready to merge")
	s.NotContains(board.Blocks, slackpost.BoardMergeAction)
}

func (s *BoardTestSuite) TestShow_MergedPRIsNotReadyToMerge() {
	s.openPR()
	s.Require().NoError(s.runs.SetPRWatch(s.Ctx, statusRunKey, prRepo, domain.PRWatch{State: "merged"}, s.Clock.Now()))

	board := s.show(s.newBoard())

	s.NotContains(board.Blocks, slackpost.BoardMergeAction)
	s.Contains(board.Blocks, "In progress")
}

func (s *BoardTestSuite) TestShow_MergeWaitingForAConflictHasNoMergeButton() {
	s.openPR()
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, statusRunKey, prRepo, true, s.Clock.Now()))

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "Ready to merge")
	s.Contains(board.Blocks, "resolves the conflict")
	s.NotContains(board.Blocks, slackpost.BoardMergeAction)
}

func (s *BoardTestSuite) TestShow_OpenAskAndPauseAreShown() {
	_, err := s.asks.Create(s.Ctx, repository.CreateAskData{IssueKey: statusRunKey, Question: "Which database?", Now: s.Clock.Now()})
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetPause(s.Ctx, statusRunKey, domain.PauseStep, nil, s.Clock.Now()))

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "waits for your answer in the thread")
	s.Contains(board.Blocks, "short of memory or CPU")
}

func (s *BoardTestSuite) TestShow_BlockedRunSaysToResumeIt() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "blocked", s.Clock.Now()))

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "stuck: resume it from the control room")
}

func (s *BoardTestSuite) TestShow_LinearDownShowsTheKeyWithoutTitle() {
	s.linear.On("IssueByKey", func(map[string]any) LinearReply { return LinearReply{Status: 500} })

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, string(statusRunKey))
	s.NotContains(board.Blocks, boardTitle)
}

func (s *BoardTestSuite) TestShow_RunOfAnotherChannelIsLeftOut() {
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: "ACM-10", Product: "widgets", ChannelID: "C2", RequestTS: "1.1", ThreadTS: "1.1",
		Phase: "qa"}, s.Clock.Now())
	s.Require().NoError(err)

	board := s.show(s.newBoard())

	s.NotContains(board.Blocks, "ACM-10")
}

func (s *BoardTestSuite) TestShow_NothingActiveSaysNothingRuns() {
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "Nothing runs")
}

func (s *BoardTestSuite) TestShow_RunningDefaultBranchTestHasAStopButton() {
	s.holdSlot(domain.TestSlot{Workspace: boardWorkspace, Repo: prRepo, ThreadTS: boardTestTS})

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "Test running")
	s.Contains(board.Blocks, "running for 25m")
	s.Contains(board.Blocks, `"action_id":"`+slackpost.BoardStopMainTestAction+`"`)
	s.Contains(board.Blocks, `"value":"`+boardTestTS+` `+prRepo+`"`)
}

func (s *BoardTestSuite) TestShow_RunningPRTestHasAStopButton() {
	s.openPR()
	s.holdSlot(domain.TestSlot{Workspace: boardWorkspace, IssueKey: statusRunKey, Repo: prRepo})

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, `"action_id":"`+slackpost.BoardStopTestAction+`"`)
	s.Contains(board.Blocks, `"value":"`+string(statusRunKey)+` `+prRepo+`"`)
}

func (s *BoardTestSuite) TestShow_TestOfAnotherWorkspaceIsLeftOut() {
	s.holdSlot(domain.TestSlot{Workspace: "other", Repo: prRepo, ThreadTS: boardTestTS})

	board := s.show(s.newBoard())

	s.NotContains(board.Blocks, "Test running")
}

func (s *BoardTestSuite) TestStopTestClick_StopsTheTestFreesTheSlotAndClosesTheRow() {
	s.holdSlot(domain.TestSlot{Workspace: boardWorkspace, Repo: prRepo, ThreadTS: boardTestTS})
	b := s.newBoard()
	board := s.show(b)

	err := b.StopTestClick(s.Ctx, controllerslack.BoardStopTestClick{ThreadTS: boardTestTS, Repo: prRepo, Row: s.row(board, "board-test")})

	s.Require().NoError(err)
	s.FileExists(filepath.Join(s.testDir, "stopped"))
	_, held, err := testslot.New(s.slots).Current()
	s.Require().NoError(err)
	s.False(held)
	updates := s.slack.Updates()
	s.Require().Len(updates, 1)
	s.Equal(board.TS, updates[0].TS)
	s.Contains(updates[0].Blocks, "Stopped the test of "+prRepo)
	s.NotContains(updates[0].Blocks, slackpost.BoardStopMainTestAction)
	s.Contains(updates[0].Blocks, string(statusRunKey))
}

func (s *BoardTestSuite) TestMergeClick_MergesThePRAndClosesTheRowAndThePRCard() {
	s.openPR()
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))
	b := s.newBoard()
	board := s.show(b)

	err := b.MergeClick(s.Ctx, controllerslack.BoardMergeClick{IssueKey: string(statusRunKey), PRURL: prURL, Row: s.row(board, "board-pr-0")})

	s.Require().NoError(err)
	log, err := os.ReadFile(filepath.Join(s.ghDir, "argv.log"))
	s.Require().NoError(err)
	s.Contains(string(log), "pr\tmerge\t"+prURL)
	updates := s.slack.Updates()
	s.Require().Len(updates, 2)
	s.Equal(board.TS, updates[0].TS)
	s.Contains(updates[0].Blocks, "Merge clicked")
	s.NotContains(updates[0].Blocks, slackpost.BoardMergeAction)
	s.Equal(prCardTS, updates[1].TS)
	s.Contains(updates[1].Blocks, "Merging…")
}

// finishRuns records three finished runs that took 80 minutes, 30 of them from implementing on.
func (s *BoardTestSuite) finishRuns() {
	start := s.Clock.Now().Add(-24 * time.Hour)
	for _, key := range []domain.IssueKey{"ACM-21", "ACM-22", "ACM-23"} {
		_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: key, Product: "widgets", ChannelID: statusChannelID,
			RequestTS: string(key), ThreadTS: string(key), Phase: "todo"}, start)
		s.Require().NoError(err)
		s.Require().NoError(s.runs.SetPhase(s.Ctx, key, "implementing", start.Add(50*time.Minute)))
		s.Require().NoError(s.runs.SetPhase(s.Ctx, key, "done", start.Add(80*time.Minute)))
		s.Require().NoError(s.runs.End(s.Ctx, key, start.Add(80*time.Minute)))
	}
}

func (s *BoardTestSuite) TestShow_RunShowsTheTimeThatFinishedRunsTookFromItsPhase() {
	s.finishRuns()
	s.Clock.Advance(8 * time.Minute)

	s.Contains(s.show(s.newBoard()).Blocks, "implementing · about 40m left", "qa still takes half of 80 minutes")
}

func (s *BoardTestSuite) TestShow_RunOfAProjectWithoutHistoryShowsARoughTime() {
	s.Contains(s.show(s.newBoard()).Blocks, "implementing · about 45m left")
}

func (s *BoardTestSuite) TestShow_PRShowsTheTimeAfterTheMerge() {
	s.openPR()
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))

	s.Contains(s.show(s.newBoard()).Blocks, "about 15m after the merge")
}

func (s *BoardTestSuite) TestShow_PausedRunShowsTheTimeAfterThePause() {
	s.Require().NoError(s.runs.SetPause(s.Ctx, statusRunKey, domain.PauseTest, nil, s.Clock.Now()))

	s.Contains(s.show(s.newBoard()).Blocks, "paused while your test runs · then about 45m")
}

func (s *BoardTestSuite) TestShow_WaitingIssueShowsTheTimeOfItsBlockerAndItsOwn() {
	s.Require().NoError(repository.NewWait(s.DB).Create(s.Ctx, domain.Wait{IssueKey: "ACM-30", ChannelID: statusChannelID,
		ThreadTS: boardTestTS, After: []domain.IssueKey{statusRunKey}}, s.Clock.Now()))

	board := s.show(s.newBoard())

	s.Contains(board.Blocks, "ACM-30")
	s.Contains(board.Blocks, "waits for "+string(statusRunKey)+" · about 1h45m left")
}
