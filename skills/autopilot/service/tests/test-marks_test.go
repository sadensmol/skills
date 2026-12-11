package tests

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	marksWorkspace = "acme"
	repeatThreadTS = "1700003333.000100"
)

type TestMarksTestSuite struct {
	statusBase
	slots *testslot.Store
	file  string
}

func TestTestMarksTestSuite(t *testing.T) {
	suite.Run(t, new(TestMarksTestSuite))
}

func (s *TestMarksTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.slots = testslot.New(s.T().TempDir())
	s.file = filepath.Join(s.T().TempDir(), "test-marks.json")
}

// update runs one update of a service that just started, so nothing is remembered but the file.
func (s *TestMarksTestSuite) update() {
	s.Require().NoError(usecase.NewTestMarks(usecase.TestMarksData{
		Workspace: marksWorkspace, Slots: s.slots, Runs: s.runs, Slack: slackpost.NewPoster(s.slack.API()), File: s.file,
	}).Update(s.Ctx))
}

func (s *TestMarksTestSuite) claim(slot domain.TestSlot) {
	_, claimed, err := s.slots.Claim(slot)
	s.Require().NoError(err)
	s.Require().True(claimed)
}

func (s *TestMarksTestSuite) reaction(method, ts string) SlackReaction {
	return SlackReaction{Method: method, Name: "test_tube", Channel: statusChannelID, TS: ts}
}

func (s *TestMarksTestSuite) TestDefaultBranchTest_MarksEachOfItsThreadsUntilItEnds() {
	s.claim(domain.TestSlot{Workspace: marksWorkspace, Repo: prRepo, ThreadTS: statusThreadTS, CardChannel: statusChannelID,
		Repeats: []domain.TestCardRef{{ChannelID: statusChannelID, ThreadTS: repeatThreadTS, TS: "9.9"}}})
	s.update()
	s.update()
	s.Equal([]SlackReaction{s.reaction("add", statusThreadTS), s.reaction("add", repeatThreadTS)}, s.slack.Reactions())

	s.Require().NoError(s.slots.Release(marksWorkspace, "", prRepo))
	s.update()
	s.update()

	s.Equal([]SlackReaction{s.reaction("remove", statusThreadTS), s.reaction("remove", repeatThreadTS)}, s.slack.Reactions()[2:])
}

func (s *TestMarksTestSuite) TestPRTest_MarksTheThreadOfItsRun() {
	s.claim(domain.TestSlot{Workspace: marksWorkspace, IssueKey: statusRunKey, Repo: prRepo})

	s.update()

	s.Equal([]SlackReaction{s.reaction("add", statusThreadTS)}, s.slack.Reactions())
}

func (s *TestMarksTestSuite) TestTestOfAnotherWorkspace_IsNotMarked() {
	s.claim(domain.TestSlot{Workspace: "globex", Repo: prRepo, ThreadTS: statusThreadTS, CardChannel: statusChannelID})

	s.update()

	s.Empty(s.slack.Reactions())
}
