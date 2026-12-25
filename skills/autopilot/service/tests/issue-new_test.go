package tests

import (
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/usecase"
)

func (s *IntakeTestSuite) issueNew(req socket.Request) socket.Response {
	relation := usecase.NewRelation(linear.NewClient(s.linear.URL(), "fake-key", nil))
	req.Verb = socket.VerbIssueNew
	return socket.NewIssueNewHandler(s.intake, relation)(s.Ctx, req)
}

func (s *IntakeTestSuite) onRelations() *[]map[string]any {
	var relations []map[string]any
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"IssueByKey": func(vars map[string]any) LinearReply {
			key := vars["id"].(string)
			return LinearReply{Data: map[string]any{"issue": map[string]any{"id": "id-" + key, "identifier": key}}}
		},
		"Blockers": func(map[string]any) LinearReply {
			return LinearReply{Data: map[string]any{"issue": map[string]any{"inverseRelations": map[string]any{"nodes": []any{}}}}}
		},
		"Block": func(vars map[string]any) LinearReply {
			relations = append(relations, vars["input"].(map[string]any))
			return LinearReply{Data: map[string]any{"issueRelationCreate": map[string]any{"success": true}}}
		},
		"Relate": func(vars map[string]any) LinearReply {
			relations = append(relations, vars["input"].(map[string]any))
			return LinearReply{Data: map[string]any{"issueRelationCreate": map[string]any{"success": true}}}
		},
	})
	return &relations
}

func (s *IntakeTestSuite) TestIssueNew_CreatesIssueInTheProjectsTeamAndLinearProjectAndStartsNoRun() {
	resp := s.issueNew(socket.Request{Project: "widgets", Text: "Rename the show command", Body: "## Goal\n\nrename it"})

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Contains(resp.Output, "ACM-7 https://linear.example/acme/issue/ACM-7")
	s.Require().Len(s.created, 1)
	in := s.created[0]
	s.Equal("team-1", in["teamId"])
	s.Equal("pr-widgets", in["projectId"])
	s.Equal("Rename the show command", in["title"])
	s.Equal("## Goal\n\nrename it", in["description"])
	s.Equal("st-todo", in["stateId"])
	s.Equal("u-key-owner", in["assigneeId"])
	s.Equal([]any{"lb-1"}, in["labelIds"])
	s.Empty(s.starter.Started())
	s.Equal(0, s.CountRows("run"))
}

func (s *IntakeTestSuite) TestIssueNew_RelatesAndBlocksTheNewIssue() {
	relations := s.onRelations()

	resp := s.issueNew(socket.Request{Project: "widgets", Text: "t", Body: "b", Related: []string{"acm-3"}, After: []string{"ACM-4"}})

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Require().Len(*relations, 2)
	s.Equal(map[string]any{"issueId": "id-ACM-7", "relatedIssueId": "id-ACM-3", "type": "related"}, (*relations)[0])
	s.Equal(map[string]any{"issueId": "id-ACM-4", "relatedIssueId": "id-ACM-7", "type": "blocks"}, (*relations)[1])
	s.Empty(s.starter.Started())
}

func (s *IntakeTestSuite) TestIssueNew_RefusesAnUnknownProjectOrAnEmptyTitle() {
	resp := s.issueNew(socket.Request{Project: "nope", Text: "t", Body: "b"})
	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "nope")

	resp = s.issueNew(socket.Request{Project: "widgets", Text: " ", Body: "b"})
	s.Equal(socket.CodeError, resp.Code)

	s.Empty(s.created)
}
