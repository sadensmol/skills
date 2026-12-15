package tests

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type HeartbeatTestSuite struct {
	statusBase
}

func TestHeartbeatTestSuite(t *testing.T) {
	suite.Run(t, new(HeartbeatTestSuite))
}

func (s *HeartbeatTestSuite) newHeartbeat(ask *usecase.Ask) *usecase.Heartbeat {
	return usecase.NewHeartbeat(usecase.HeartbeatData{
		Registry: testRegistry(),
		Quiet:    30 * time.Minute,
		Tick:     time.Minute,
		Linear:   linear.NewClient(s.linear.URL(), "k", nil),
		Runs:     s.runs,
		Asks:     s.asks,
		Guard:    ask,
		Sessions: agterm.New(s.fakeAgterm(), "/tmp/ap-test.sock"),
		Now:      s.Clock.Now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			s.Clock.Advance(d)
			return ctx.Err()
		},
	})
}

func (s *HeartbeatTestSuite) TestEveryTickShowsThePhaseUnderTheRunSession() {
	hb := s.newHeartbeat(s.newAsk())

	s.Require().NoError(hb.Tick(s.Ctx))

	data, err := os.ReadFile(filepath.Join(os.Getenv("FAKE_AGTERM_DIR"), "argv.log"))
	s.Require().NoError(err)
	s.Contains(strings.Split(strings.TrimSpace(string(data)), "\n"),
		"session\tinfo\t--socket\t/tmp/ap-test.sock\t--target\tsess-1\t--hide-after\t180\tphase: implementing")
}

func (s *HeartbeatTestSuite) TestParkedRunGetsNoPhaseLineBecauseItsSessionIsClosed() {
	s.Require().NoError(s.runs.SetPause(s.Ctx, statusRunKey, domain.PauseParked, nil, s.Clock.Now()))
	hb := s.newHeartbeat(s.newAsk())

	s.Require().NoError(hb.Tick(s.Ctx))

	data, err := os.ReadFile(filepath.Join(os.Getenv("FAKE_AGTERM_DIR"), "argv.log"))
	if err != nil {
		s.Require().ErrorIs(err, os.ErrNotExist)
	}
	s.NotContains(string(data), "session\tinfo")
}

func (s *HeartbeatTestSuite) TestTickCopiesTheLinearPriorityToTheRun() {
	s.linear.On("Priorities", func(vars map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"i0": map[string]any{"identifier": vars["k0"], "priority": 2}}}
	})
	hb := s.newHeartbeat(s.newAsk())

	s.Require().NoError(hb.Tick(s.Ctx))

	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PriorityHigh, run.Priority)
}

func (s *HeartbeatTestSuite) TestIssueCreatedAtBackfillsWithoutChangingTheRunOrProofs() {
	before, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	created := s.Clock.Now().Add(-72*time.Hour).Add(987654321*time.Nanosecond)
	s.Require().NoError(s.runs.SetPriority(s.Ctx, statusRunKey, domain.PriorityHigh, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPause(s.Ctx, statusRunKey, domain.PauseLane, nil, s.Clock.Now()))
	s.Require().NoError(s.runs.SetRedBase(s.Ctx, statusRunKey, domain.RedBase{Repo:"acme-api",BaseSHA:"original",TestsSHA:"tests"}, s.Clock.Now()))
	_, err = s.runs.IncLoop(s.Ctx, statusRunKey, domain.LoopGate, s.Clock.Now())
	s.Require().NoError(err)
	s.linear.On("IssueByKey", func(vars map[string]any) LinearReply {
		return LinearReply{Data:map[string]any{"issue":map[string]any{"id":"issue","identifier":vars["id"],"createdAt":created.Format(time.RFC3339Nano)}}}
	})
	hb := s.newHeartbeat(s.newAsk())
	s.Require().NoError(hb.Tick(s.Ctx))
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(created, run.IssueCreatedAt)
	s.Equal(before.CreatedAt, run.CreatedAt)
	s.Equal(before.Phase, run.Phase)
	s.Equal(domain.PriorityHigh, run.Priority)
	s.Equal(domain.PauseLane, run.Pause)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal("original", repos[0].RedBaseSHA)
	loops, err := s.runs.Loops(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(1, loops[domain.LoopGate])
}

func (s *HeartbeatTestSuite) TestMissingIssueCreatedAtStaysUnknownAndRetries() {
	hb := s.newHeartbeat(s.newAsk())
	s.Require().NoError(hb.Tick(s.Ctx))
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(run.IssueCreatedAt.IsZero())
	created := s.Clock.Now().Add(-time.Hour)
	s.linear.On("IssueByKey", func(vars map[string]any) LinearReply {
		return LinearReply{Data:map[string]any{"issue":map[string]any{"id":"issue","identifier":vars["id"],"createdAt":created.Format(time.RFC3339Nano)}}}
	})
	s.Require().NoError(hb.Tick(s.Ctx))
	run, err = s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(created, run.IssueCreatedAt)
}

func (s *HeartbeatTestSuite) TestStartupIssueDateRefreshRetriesErrorsAndRejectsWrongIssues() {
	hb := s.newHeartbeat(s.newAsk())
	s.linear.On("IssueByKey", func(map[string]any) LinearReply { return LinearReply{Status:503} })
	s.Require().NoError(hb.RefreshIssueCreatedAt(s.Ctx))
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(run.IssueCreatedAt.IsZero())
	created := s.Clock.Now().Add(-time.Hour)
	s.linear.On("IssueByKey", func(map[string]any) LinearReply {
		return LinearReply{Data:map[string]any{"issue":map[string]any{"identifier":"ACM-404","createdAt":created.Format(time.RFC3339Nano)}}}
	})
	s.Require().NoError(hb.RefreshIssueCreatedAt(s.Ctx))
	run, err = s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.True(run.IssueCreatedAt.IsZero())
	s.linear.On("IssueByKey", func(vars map[string]any) LinearReply {
		return LinearReply{Data:map[string]any{"issue":map[string]any{"identifier":vars["id"],"createdAt":created.Format(time.RFC3339Nano)}}}
	})
	s.Require().NoError(hb.RefreshIssueCreatedAt(s.Ctx))
	run, err = s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Equal(created, run.IssueCreatedAt)
	reads := len(s.linear.Requests())
	s.Require().NoError(hb.RefreshIssueCreatedAt(s.Ctx))
	s.Len(s.linear.Requests(), reads)
	for _, request := range s.linear.Requests() {
		s.Equal("IssueByKey", request.Operation)
	}
}

func (s *HeartbeatTestSuite) TestPhaseLineIsSkippedWhenAgtermServesNoInfoLine() {
	s.Require().NoError(os.WriteFile(filepath.Join(os.Getenv("FAKE_AGTERM_DIR"), "info-unavailable"), nil, 0o600))

	err := agterm.New(s.fakeAgterm(), "/tmp/ap-test.sock").SetInfo(s.Ctx, "sess-1", "phase: implementing", time.Minute)

	s.Require().NoError(err)
}

func (s *HeartbeatTestSuite) TestOneStatusCheckAfterThirtyQuietMinutesAndNoThreadPost() {
	s.current = "Done"
	hb := s.newHeartbeat(s.newAsk())

	s.Clock.Advance(29 * time.Minute)
	s.Require().NoError(hb.Tick(s.Ctx))
	s.Empty(s.stateChanges())

	s.Clock.Advance(time.Minute)
	s.Require().NoError(hb.Tick(s.Ctx))
	s.Require().NoError(hb.Tick(s.Ctx))

	s.Equal([]string{"st-In Progress"}, s.stateChanges())
	s.Empty(s.texts())
}

func (s *HeartbeatTestSuite) TestAnyPostResetsTheTimer() {
	s.current = "Done"
	ask := s.newAsk()
	hb := s.newHeartbeat(ask)
	status := s.newStatus(ask, 3)
	s.Clock.Advance(25 * time.Minute)
	s.Require().NoError(status.Post(s.Ctx, statusRunKey, "progress"))
	s.Clock.Advance(25 * time.Minute)

	s.Require().NoError(hb.Tick(s.Ctx))

	s.Empty(s.stateChanges())

	s.Clock.Advance(5 * time.Minute)
	s.Require().NoError(hb.Tick(s.Ctx))
	s.Equal([]string{"st-In Progress"}, s.stateChanges())
	s.Equal([]string{"progress"}, s.texts())
}

func (s *HeartbeatTestSuite) TestDriftedLinearStatusIsReset() {
	s.current = "Done"
	hb := s.newHeartbeat(s.newAsk())
	s.Clock.Advance(31 * time.Minute)

	s.Require().NoError(hb.Tick(s.Ctx))

	s.Equal([]string{"st-In Progress"}, s.stateChanges())
}

func (s *HeartbeatTestSuite) TestMatchingLinearStatusIsLeftAlone() {
	hb := s.newHeartbeat(s.newAsk())
	s.Clock.Advance(31 * time.Minute)

	s.Require().NoError(hb.Tick(s.Ctx))

	s.Empty(s.stateChanges())
}

func (s *HeartbeatTestSuite) TestOpenAskExpectsBlocked() {
	s.current = "Blocked"
	_, err := s.asks.Create(s.Ctx, repository.CreateAskData{IssueKey: statusRunKey, Question: "q", Now: s.Clock.Now()})
	s.Require().NoError(err)
	hb := s.newHeartbeat(s.newAsk())
	s.Clock.Advance(31 * time.Minute)

	s.Require().NoError(hb.Tick(s.Ctx))

	s.Empty(s.stateChanges())
}

func (s *HeartbeatTestSuite) TestEndedRunGetsNoHeartbeat() {
	s.current = "Done"
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))
	hb := s.newHeartbeat(s.newAsk())
	s.Clock.Advance(31 * time.Minute)

	s.Require().NoError(hb.Tick(s.Ctx))

	s.Empty(s.stateChanges())
	s.Empty(s.texts())
}

func (s *HeartbeatTestSuite) TestRunStopsWhenContextEnds() {
	hb := s.newHeartbeat(s.newAsk())
	ctx, cancel := context.WithCancel(s.Ctx)
	cancel()

	err := hb.Run(ctx)

	s.True(errors.Is(err, context.Canceled))
}
