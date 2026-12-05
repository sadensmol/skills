package tests

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const laterRunKey = domain.IssueKey("ACM-10")

type PriorityTestSuite struct {
	statusBase
}

func TestPriorityTestSuite(t *testing.T) {
	suite.Run(t, new(PriorityTestSuite))
}

func (s *PriorityTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.Clock.Advance(time.Minute)
	_, err := s.runs.Create(s.Ctx, domain.Run{
		IssueKey: laterRunKey, Product: "widgets", ChannelID: statusChannelID, RequestTS: "1700002999.001000", Phase: "implementing",
	}, s.Clock.Now())
	s.Require().NoError(err)
	s.linear.On("SetPriority", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issueUpdate": map[string]any{"success": true}}}
	})
}

func (s *PriorityTestSuite) handler() socket.HandlerFunc {
	return socket.NewPriorityHandler(usecase.NewRunPriority(usecase.RunPriorityData{
		Linear: linear.NewClient(s.linear.URL(), "k", nil),
		Runs:   s.runs,
		Now:    s.Clock.Now,
	}))
}

func (s *PriorityTestSuite) activeKeys() []domain.IssueKey {
	runs, err := s.runs.ListActive(s.Ctx)
	s.Require().NoError(err)
	var keys []domain.IssueKey
	for _, run := range runs {
		keys = append(keys, run.IssueKey)
	}
	return keys
}

func (s *PriorityTestSuite) setPriorityCalls() []map[string]any {
	var calls []map[string]any
	for _, req := range s.linear.Requests() {
		if req.Operation == "SetPriority" {
			calls = append(calls, req.Variables)
		}
	}
	return calls
}

func (s *PriorityTestSuite) TestWithoutPrioritiesTheOldestRunComesFirst() {
	s.Equal([]domain.IssueKey{statusRunKey, laterRunKey}, s.activeKeys())
}

func (s *PriorityTestSuite) TestPriorityVerbPutsTheRunFirstAndSetsItInLinear() {
	resp := s.handler()(context.Background(), socket.Request{Verb: socket.VerbPriority, Key: string(laterRunKey), Text: "high"})

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal("ACM-10 priority high", resp.Output)
	s.Equal([]domain.IssueKey{laterRunKey, statusRunKey}, s.activeKeys())
	s.Equal([]map[string]any{{"id": "iss-1", "priority": float64(2)}}, s.setPriorityCalls())
}

func (s *PriorityTestSuite) TestUrgentGoesBeforeHighAndLowBeforeNone() {
	s.Require().NoError(s.runs.SetPriority(s.Ctx, statusRunKey, domain.PriorityLow, s.Clock.Now()))

	s.Equal([]domain.IssueKey{statusRunKey, laterRunKey}, s.activeKeys())

	s.Require().NoError(s.runs.SetPriority(s.Ctx, laterRunKey, domain.PriorityUrgent, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPriority(s.Ctx, statusRunKey, domain.PriorityHigh, s.Clock.Now()))

	s.Equal([]domain.IssueKey{laterRunKey, statusRunKey}, s.activeKeys())
}

func (s *PriorityTestSuite) TestUnknownLevelChangesNothing() {
	resp := s.handler()(context.Background(), socket.Request{Verb: socket.VerbPriority, Key: string(laterRunKey), Text: "huge"})

	s.Equal(socket.CodeError, resp.Code)
	s.Empty(s.setPriorityCalls())
	s.Equal([]domain.IssueKey{statusRunKey, laterRunKey}, s.activeKeys())
}

func (s *PriorityTestSuite) TestKeyWithNoRunIsRefused() {
	resp := s.handler()(context.Background(), socket.Request{Verb: socket.VerbPriority, Key: "ACM-404", Text: "high"})

	s.Equal(socket.CodeError, resp.Code)
	s.Empty(s.setPriorityCalls())
}
