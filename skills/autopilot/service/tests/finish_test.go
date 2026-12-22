package tests

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/git"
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
	return s.newFinisherWith(ask, func(*usecase.FinisherData) {})
}

func (s *FinishTestSuite) newFinisherWith(ask *usecase.Ask, change func(*usecase.FinisherData)) *usecase.Finisher {
	fakeBin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
	s.Require().NoError(err)
	d := usecase.FinisherData{
		Registry: testRegistry(),
		Linear:   linear.NewClient(s.linear.URL(), "k", nil),
		Slack:    slackpost.NewPoster(s.slack.API()),
		Runs:     s.runs,
		Asks:     ask,
		Sessions: agterm.New(fakeBin, "/tmp/ap-test.sock"),
		Guard:    ask,
		Git:      git.New(),
		Now:      s.Clock.Now,
	}
	change(&d)
	return usecase.NewFinisher(d)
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

// cancelOnClose cancels the caller's request when the run session closes, as the CLI in that session then exits.
type cancelOnClose struct {
	usecase.ISessionCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close(ctx context.Context, sessionID string) error {
	err := c.ISessionCloser.Close(ctx, sessionID)
	c.cancel()
	return err
}

func (s *FinishTestSuite) TestFinish_SlackUpdatesSurviveTheCallerClosingWithItsSession() {
	ctx, cancel := context.WithCancel(s.Ctx)
	defer cancel()
	f := s.newFinisherWith(s.newAsk(), func(d *usecase.FinisherData) {
		d.Sessions = cancelOnClose{ISessionCloser: d.Sessions, cancel: cancel}
	})

	s.Require().NoError(f.Finish(ctx, statusRunKey))

	s.Contains(s.slack.Reactions(), SlackReaction{Method: "add", Name: slackpost.ReactionDone, Channel: statusChannelID, TS: statusThreadTS})
	s.Contains(s.slack.Reactions(), SlackReaction{Method: "remove", Name: slackpost.ReactionWorking, Channel: statusChannelID, TS: statusThreadTS})
	s.Require().Len(s.slack.Updates(), 1, "the done card is written although the caller's request ended")
}

func (s *FinishTestSuite) TestFinish_RunWithAPRIsRefused() {
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, "acme-api", "https://github.com/acme/acme-api/pull/7", s.Clock.Now()))

	err := s.newFinisher(s.newAsk()).Finish(s.Ctx, statusRunKey)

	s.Require().Error(err)
	s.Contains(err.Error(), "pull/7")
	s.assertRunning()
}

func (s *FinishTestSuite) TestFinish_RunInReviewIsRefused() {
	s.cloneRunCheckout()
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "review", s.Clock.Now()))

	err := s.newFinisher(s.newAsk()).Finish(s.Ctx, statusRunKey)

	s.Require().Error(err)
	s.Contains(err.Error(), "review")
	s.assertRunning()
}

func (s *FinishTestSuite) TestFinish_QARunWithoutChangesEndsDone() {
	checkout := s.cloneRunCheckout()
	s.Require().NoError(os.MkdirAll(filepath.Join(checkout, ".autopilot"), 0o755))
	s.Require().NoError(os.WriteFile(filepath.Join(checkout, ".autopilot", "state.json"), []byte("{}"), 0o644))
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "qa", s.Clock.Now()))

	s.Require().NoError(s.newFinisher(s.newAsk()).Finish(s.Ctx, statusRunKey))

	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero())
	s.Equal(domain.Phase("done"), run.Phase)
	s.Equal([]string{"st-Done"}, s.stateChanges())
}

func (s *FinishTestSuite) TestFinish_QARunWithCodeChangeIsRefused() {
	cases := []struct {
		name   string
		change func(checkout string)
		reason string
	}{
		{
			name: "commit ahead of the default branch",
			change: func(checkout string) {
				s.Require().NoError(os.WriteFile(filepath.Join(checkout, "fix.go"), []byte("package fix\n"), 0o644))
				s.runGit(checkout, "add", "fix.go")
				s.runGit(checkout, "commit", "-m", "fix")
			},
			reason: "ahead",
		},
		{
			name: "uncommitted file outside .autopilot",
			change: func(checkout string) {
				s.Require().NoError(os.WriteFile(filepath.Join(checkout, "a.txt"), []byte("changed\n"), 0o644))
			},
			reason: "a.txt",
		},
	}
	for _, c := range cases {
		s.Run(c.name, func() {
			s.SetupTest()
			c.change(s.cloneRunCheckout())
			s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "qa", s.Clock.Now()))

			err := s.newFinisher(s.newAsk()).Finish(s.Ctx, statusRunKey)

			s.Require().Error(err)
			s.Contains(err.Error(), "acme-api")
			s.Contains(err.Error(), c.reason)
			s.assertRunning()
		})
	}
}

// cloneRunCheckout puts the run's checkout of acme-api, on a run branch at origin's main, under the run's worktree base.
func (s *FinishTestSuite) cloneRunCheckout() string {
	origin := filepath.Join(s.T().TempDir(), "acme-api.git")
	s.runGit(s.T().TempDir(), "init", "--bare", "-b", "main", origin)
	seed := s.T().TempDir()
	s.runGit(seed, "init", "-b", "main")
	s.Require().NoError(os.WriteFile(filepath.Join(seed, "a.txt"), []byte("base\n"), 0o644))
	s.runGit(seed, "add", "a.txt")
	s.runGit(seed, "commit", "-m", "base")
	s.runGit(seed, "push", origin, "main")
	checkout := filepath.Join(s.base, "acme-api")
	s.runGit(s.T().TempDir(), "clone", "-b", "main", origin, checkout)
	s.runGit(checkout, "checkout", "-b", "kim/acm-9")
	return checkout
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
