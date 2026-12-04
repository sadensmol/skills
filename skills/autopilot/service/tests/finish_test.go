package tests

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const finishCardTS = "1700002000.000600"

type FinishTestSuite struct {
	statusBase
}

func TestFinishTestSuite(t *testing.T) {
	suite.Run(t, new(FinishTestSuite))
}

func (s *FinishTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.Require().NoError(s.runs.SetCardTS(s.Ctx, statusRunKey, finishCardTS, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "planning", s.Clock.Now()))
	s.Require().NoError(os.MkdirAll(filepath.Join(s.base, "run"), 0o755))
	s.Require().NoError(os.WriteFile(filepath.Join(s.base, "run", "run-log.md"), []byte("- setup"), 0o644))
}

func (s *FinishTestSuite) newFinisher(ask *usecase.Ask) *usecase.Finisher {
	fakeBin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
	s.Require().NoError(err)
	return usecase.NewFinisher(usecase.FinisherData{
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

func (s *FinishTestSuite) agtermLog() string {
	data, err := os.ReadFile(filepath.Join(os.Getenv("FAKE_AGTERM_DIR"), "argv.log"))
	if os.IsNotExist(err) {
		return ""
	}
	s.Require().NoError(err)
	return string(data)
}

func (s *FinishTestSuite) TestFinish_PlanningRunWithoutAPREndsDone() {
	ask := s.newAsk()
	_, err := ask.Open(s.Ctx, statusRunKey, "Which flag?", nil)
	s.Require().NoError(err)

	s.Require().NoError(s.newFinisher(ask).Finish(s.Ctx, statusRunKey))

	s.Equal([]string{"st-Blocked", "st-Done"}, s.stateChanges(), "the open ask blocked the issue, the finish sets it done")
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero())
	s.Equal(domain.Phase("done"), run.Phase)
	_, err = s.asks.FindOpen(s.Ctx, statusRunKey)
	s.ErrorIs(err, domain.ErrNotFound, "a finish closes the open asks")
	s.Equal("✅ ACM-9 done.", s.texts()[len(s.texts())-1])
	s.Contains(s.agtermLog(), "session\tclose\t--socket\t/tmp/ap-test.sock\t--target\tsess-1")
	s.Contains(s.slack.Reactions(), SlackReaction{Method: "remove", Name: slackpost.ReactionWorking, Channel: statusChannelID, TS: statusThreadTS})
	s.Contains(s.slack.Reactions(), SlackReaction{Method: "add", Name: slackpost.ReactionDone, Channel: statusChannelID, TS: statusThreadTS})
	updates := s.slack.Updates()
	s.Require().Len(updates, 1)
	s.Equal(finishCardTS, updates[0].TS)
	s.NotContains(updates[0].Blocks, slackpost.CancelAction, "a done card has no Cancel button")
	s.FileExists(filepath.Join(s.base, "run", "run-log.md"), "the worktree stays")
}

func (s *FinishTestSuite) TestFinish_RunWithAPRIsRefused() {
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, "acme-api", "https://github.com/acme/acme-api/pull/7", s.Clock.Now()))

	err := s.newFinisher(s.newAsk()).Finish(s.Ctx, statusRunKey)

	s.Require().Error(err)
	s.Contains(err.Error(), "pull/7")
	s.assertRunning()
}

func (s *FinishTestSuite) TestFinish_RunPastPlanningIsRefused() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "implementing", s.Clock.Now()))

	err := s.newFinisher(s.newAsk()).Finish(s.Ctx, statusRunKey)

	s.Require().Error(err)
	s.Contains(err.Error(), "implementing")
	s.assertRunning()
}

func (s *FinishTestSuite) TestFinish_SecondFinishChangesNothing() {
	f := s.newFinisher(s.newAsk())
	s.Require().NoError(f.Finish(s.Ctx, statusRunKey))
	posts, changes := len(s.slack.Posts()), len(s.stateChanges())

	s.Require().NoError(f.Finish(s.Ctx, statusRunKey))

	s.Len(s.slack.Posts(), posts)
	s.Len(s.stateChanges(), changes)
}

func (s *FinishTestSuite) assertRunning() {
	s.Empty(s.stateChanges())
	s.Empty(s.slack.Posts())
	s.NotContains(s.agtermLog(), "session\tclose")
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(run.EndedAt.IsZero())
}
