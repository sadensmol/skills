package tests_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/tests"
)

const (
	hostWaitFirstRequest  = "run ACM-1: add the Linear app to the project channel; needs the browser"
	hostWaitSecondRequest = "run ACM-1: sign in to the tracker in the host browser"
)

type HostWaitRepositoryTestSuite struct {
	tests.Suite
	waits *repository.HostWait
	runs  *repository.Run
}

func TestHostWaitRepositoryTestSuite(t *testing.T) {
	suite.Run(t, &HostWaitRepositoryTestSuite{})
}

func (s *HostWaitRepositoryTestSuite) SetupTest() {
	s.Suite.SetupTest()
	s.waits = repository.NewHostWait(s.DB)
	s.runs = repository.NewRun(s.DB)
	for i, key := range []domain.IssueKey{"ACM-1", "ACM-2"} {
		ts := []string{"1.1", "2.2"}[i]
		_, err := s.runs.Create(s.Ctx, domain.Run{
			IssueKey: key, Product: "widgets", ChannelID: "C1", RequestTS: ts, ThreadTS: ts, Phase: domain.Phase("implementing"),
		}, s.Clock.Now())
		s.Require().NoError(err)
	}
}

func (s *HostWaitRepositoryTestSuite) open(key domain.IssueKey, request string) {
	s.Require().NoError(s.waits.Open(s.Ctx, key, request, s.Clock.Now()))
}

func (s *HostWaitRepositoryTestSuite) TestOpenWaitIsFoundWithItsRequestAndStart() {
	s.open("ACM-1", hostWaitFirstRequest)

	wait, err := s.waits.FindOpen(s.Ctx, "ACM-1")

	s.Require().NoError(err)
	s.Equal(domain.IssueKey("ACM-1"), wait.IssueKey)
	s.Equal(hostWaitFirstRequest, wait.Request)
	s.True(s.Clock.Now().Equal(wait.CreatedAt), "created at %s", wait.CreatedAt)
	s.True(wait.EscalatedAt.IsZero())
	_, err = s.waits.FindOpen(s.Ctx, "ACM-2")
	s.ErrorIs(err, domain.ErrNotFound)
}

func (s *HostWaitRepositoryTestSuite) TestWaitOfAnUnknownRunIsRefused() {
	err := s.waits.Open(s.Ctx, "ACM-404", hostWaitFirstRequest, s.Clock.Now())

	s.Error(err)
	s.Zero(s.CountRows("host_wait"))
}

func (s *HostWaitRepositoryTestSuite) TestEndClosesOnlyTheWaitOfItsRun() {
	s.open("ACM-1", hostWaitFirstRequest)
	s.open("ACM-2", hostWaitSecondRequest)

	s.Require().NoError(s.waits.End(s.Ctx, "ACM-1"))

	_, err := s.waits.FindOpen(s.Ctx, "ACM-1")
	s.ErrorIs(err, domain.ErrNotFound)
	other, err := s.waits.FindOpen(s.Ctx, "ACM-2")
	s.Require().NoError(err)
	s.Equal(hostWaitSecondRequest, other.Request)
	s.NoError(s.waits.End(s.Ctx, "ACM-1"), "ending a run with no host wait is no error")
}

func (s *HostWaitRepositoryTestSuite) TestNewRequestReplacesTheOpenWaitAndResetsItsEscalation() {
	s.open("ACM-1", hostWaitFirstRequest)
	first, err := s.waits.FindOpen(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Clock.Advance(time.Hour)
	s.Require().NoError(s.waits.Escalate(s.Ctx, first, s.Clock.Now()))
	s.Clock.Advance(time.Hour)

	s.open("ACM-1", hostWaitSecondRequest)

	wait, err := s.waits.FindOpen(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Equal(hostWaitSecondRequest, wait.Request)
	s.True(s.Clock.Now().Equal(wait.CreatedAt), "created at %s", wait.CreatedAt)
	s.True(wait.EscalatedAt.IsZero(), "a new request has its own escalation")
	s.Equal(1, s.CountRows("host_wait"))
}

func (s *HostWaitRepositoryTestSuite) TestEscalationOfAReplacedRequestDoesNotMarkTheNewOne() {
	s.open("ACM-1", hostWaitFirstRequest)
	first, err := s.waits.FindOpen(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Clock.Advance(30 * time.Minute)
	s.open("ACM-1", hostWaitSecondRequest)
	s.Clock.Advance(30 * time.Minute)

	s.Require().NoError(s.waits.Escalate(s.Ctx, first, s.Clock.Now()))

	wait, err := s.waits.FindOpen(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Equal(hostWaitSecondRequest, wait.Request)
	s.True(wait.EscalatedAt.IsZero(), "escalated at %s", wait.EscalatedAt)
}

func (s *HostWaitRepositoryTestSuite) TestWaitAndItsEscalationSurviveADatabaseReopen() {
	s.open("ACM-1", hostWaitFirstRequest)
	created := s.Clock.Now()
	first, err := s.waits.FindOpen(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Clock.Advance(time.Hour)
	s.Require().NoError(s.waits.Escalate(s.Ctx, first, s.Clock.Now()))

	s.Require().NoError(s.DB.Close())
	db, err := repository.Open(s.Ctx, s.DBPath)
	s.Require().NoError(err)
	s.DB = db

	wait, err := repository.NewHostWait(s.DB).FindOpen(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Equal(hostWaitFirstRequest, wait.Request)
	s.True(created.Equal(wait.CreatedAt), "created at %s", wait.CreatedAt)
	s.True(s.Clock.Now().Equal(wait.EscalatedAt), "escalated at %s", wait.EscalatedAt)
}

func (s *HostWaitRepositoryTestSuite) TestReopenedRunStartsWithNoHostWait() {
	s.open("ACM-1", hostWaitFirstRequest)
	s.open("ACM-2", hostWaitSecondRequest)
	s.Require().NoError(s.runs.End(s.Ctx, "ACM-1", s.Clock.Now()))

	s.Require().NoError(s.runs.Reopen(s.Ctx, "ACM-1", domain.Phase("planning"), s.Clock.Now()))

	_, err := s.waits.FindOpen(s.Ctx, "ACM-1")
	s.ErrorIs(err, domain.ErrNotFound)
	_, err = s.waits.FindOpen(s.Ctx, "ACM-2")
	s.NoError(err)
}

func (s *HostWaitRepositoryTestSuite) TestStoreFailuresAreErrorsNotAMissingWait() {
	// fails when a store failure reads as "no host wait" or is dropped, so a valid wait is lost without a word
	s.open("ACM-1", hostWaitFirstRequest)
	wait, err := s.waits.FindOpen(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	db, err := repository.Open(s.Ctx, s.DBPath)
	s.Require().NoError(err)
	closed := repository.NewHostWait(db)
	s.Require().NoError(db.Close())

	_, err = closed.FindOpen(s.Ctx, "ACM-1")
	s.Error(err)
	s.NotErrorIs(err, domain.ErrNotFound)
	s.Error(closed.Escalate(s.Ctx, wait, s.Clock.Now()))
	s.Error(closed.End(s.Ctx, "ACM-1"))
}

func (s *HostWaitRepositoryTestSuite) TestACorruptTimeIsAnErrorNotAWait() {
	// fails when a corrupt stored time reads as the zero time, which makes the wait look ancient and ends it at once
	for _, row := range [][2]string{{"not a time", ""}, {"2026-11-14T05:00:00Z", "not a time"}} {
		_, err := s.DB.ExecContext(s.Ctx, `INSERT OR REPLACE INTO host_wait (issue_key, request, created_at, escalated_at) VALUES ('ACM-1', 'r', ?, NULLIF(?, ''))`, row[0], row[1])
		s.Require().NoError(err)

		_, err = s.waits.FindOpen(s.Ctx, "ACM-1")

		s.Error(err, "%q", row)
		s.NotErrorIs(err, domain.ErrNotFound, "%q", row)
	}
}
