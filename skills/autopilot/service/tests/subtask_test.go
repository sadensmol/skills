package tests

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type SubtaskTestSuite struct {
	statusBase
}

func TestSubtaskTestSuite(t *testing.T) {
	suite.Run(t, new(SubtaskTestSuite))
}

func (s *SubtaskTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.linear.On("IssuePlacement", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{
			"id": "iss-1", "team": map[string]any{"id": "team-1"}, "project": map[string]any{"id": "proj-1"},
		}}}
	})
	s.linear.On("CreateIssue", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issueCreate": map[string]any{"success": true, "issue": map[string]any{
			"id": "iss-2", "identifier": "ACM-10", "title": "Split the parser", "url": "https://linear.example/ACM-10",
		}}}}
	})
}

func (s *SubtaskTestSuite) handler() socket.HandlerFunc {
	return socket.NewSubtaskHandler(usecase.NewSubtasker(usecase.SubtaskerData{
		Linear: linear.NewClient(s.linear.URL(), "k", nil),
		Runs:   s.runs,
	}))
}

func (s *SubtaskTestSuite) creates() []LinearRequest {
	var out []LinearRequest
	for _, r := range s.linear.Requests() {
		if r.Operation == "CreateIssue" {
			out = append(out, r)
		}
	}
	return out
}

func (s *SubtaskTestSuite) TestSubtaskCreatesAChildIssueInTheTeamAndProjectOfTheRun() {
	resp := s.handler()(s.Ctx, socket.Request{Verb: socket.VerbSubtask, Key: string(statusRunKey), Text: "Split the parser", Body: "## Goal\n\nsplit it"})

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal("ACM-10 https://linear.example/ACM-10", resp.Output)
	got := s.creates()
	s.Require().Len(got, 1)
	in := got[0].Variables["input"].(map[string]any)
	s.Equal("iss-1", in["parentId"])
	s.Equal("team-1", in["teamId"])
	s.Equal("proj-1", in["projectId"])
	s.Equal("Split the parser", in["title"])
	s.Equal("## Goal\n\nsplit it", in["description"])
}

func (s *SubtaskTestSuite) TestParentWithoutProjectCreatesAChildWithoutProject() {
	s.linear.On("IssuePlacement", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{"id": "iss-1", "team": map[string]any{"id": "team-1"}, "project": nil}}}
	})

	resp := s.handler()(s.Ctx, socket.Request{Verb: socket.VerbSubtask, Key: string(statusRunKey), Text: "t", Body: "b"})

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	in := s.creates()[0].Variables["input"].(map[string]any)
	s.NotContains(in, "projectId")
}

func (s *SubtaskTestSuite) TestEmptyTitleIsRefused() {
	resp := s.handler()(s.Ctx, socket.Request{Verb: socket.VerbSubtask, Key: string(statusRunKey), Text: " ", Body: "b"})

	s.Equal(socket.CodeError, resp.Code)
	s.Empty(s.creates())
}

func (s *SubtaskTestSuite) TestUnknownRunIsAClearError() {
	resp := s.handler()(s.Ctx, socket.Request{Verb: socket.VerbSubtask, Key: "ACM-404", Text: "t", Body: "b"})

	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "ACM-404")
	s.Empty(s.creates())
}

func (s *SubtaskTestSuite) TestEndedRunIsAClearError() {
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))

	resp := s.handler()(s.Ctx, socket.Request{Verb: socket.VerbSubtask, Key: string(statusRunKey), Text: "t", Body: "b"})

	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "has ended")
	s.Empty(s.creates())
}

func (s *SubtaskTestSuite) TestLinearFailureIsReturned() {
	s.linear.On("CreateIssue", func(map[string]any) LinearReply { return LinearReply{Status: 500, Body: "boom"} })

	resp := s.handler()(s.Ctx, socket.Request{Verb: socket.VerbSubtask, Key: string(statusRunKey), Text: "t", Body: "b"})

	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "cannot create a child issue")
}
