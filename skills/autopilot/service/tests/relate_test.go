package tests

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type RelateTestSuite struct {
	statusBase
	blockers []any
}

func TestRelateTestSuite(t *testing.T) {
	suite.Run(t, new(RelateTestSuite))
}

func (s *RelateTestSuite) SetupTest() {
	s.statusBase.SetupTest()
	s.blockers = []any{}
	s.linear.On("IssueByKey", func(vars map[string]any) LinearReply {
		key := vars["id"].(string)
		return LinearReply{Data: map[string]any{"issue": map[string]any{"id": "id-" + key, "identifier": key}}}
	})
	s.linear.On("Blockers", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{"inverseRelations": map[string]any{"nodes": s.blockers}}}}
	})
	for _, op := range []string{"Block", "Relate"} {
		s.linear.On(op, func(map[string]any) LinearReply {
			return LinearReply{Data: map[string]any{"issueRelationCreate": map[string]any{"success": true}}}
		})
	}
}

func (s *RelateTestSuite) relate(key, kind, other string) socket.Response {
	handler := socket.NewRelateHandler(usecase.NewRelation(linear.NewClient(s.linear.URL(), "k", nil)))
	return handler(s.Ctx, socket.Request{Verb: socket.VerbRelate, Key: key, Text: kind, After: []string{other}})
}

func (s *RelateTestSuite) relations() []any {
	var inputs []any
	for _, req := range s.linear.Requests() {
		if req.Operation == "Block" || req.Operation == "Relate" {
			inputs = append(inputs, req.Variables["input"])
		}
	}
	return inputs
}

func (s *RelateTestSuite) TestBlockedByMakesTheOtherIssueBlockThisOne() {
	resp := s.relate("ACM-10", "blocked-by", "ACM-9")

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal([]any{map[string]any{"issueId": "id-ACM-9", "relatedIssueId": "id-ACM-10", "type": "blocks"}}, s.relations())
}

func (s *RelateTestSuite) TestRelatedMarksBothIssuesAsRelated() {
	resp := s.relate("ACM-10", "related", "ACM-9")

	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal([]any{map[string]any{"issueId": "id-ACM-10", "relatedIssueId": "id-ACM-9", "type": "related"}}, s.relations())
}

func (s *RelateTestSuite) TestBlockedByRefusesTwoIssuesThatWaitForEachOther() {
	s.blockers = []any{map[string]any{"type": "blocks", "issue": map[string]any{"identifier": "ACM-10"}}}

	resp := s.relate("ACM-10", "blocked-by", "ACM-9")

	s.Equal(socket.CodeError, resp.Code)
	s.Contains(resp.Error, "already blocks")
	s.Empty(s.relations())
}

func (s *RelateTestSuite) TestWrongKindAndSameIssueAreRefused() {
	s.Equal(socket.CodeError, s.relate("ACM-10", "duplicates", "ACM-9").Code)
	s.Equal(socket.CodeError, s.relate("ACM-10", "related", "ACM-10").Code)
	s.Empty(s.relations())
}

func (s *RelateTestSuite) TestBlockedByNotifiesOnBlockCallbackAndRelatedDoesNot() {
	// ensures StallWatch blocker cache is invalidated when autopilot relate adds a blocked-by relation
	var notified []domain.IssueKey
	rel := usecase.NewRelation(linear.NewClient(s.linear.URL(), "k", nil))
	rel.OnBlock(func(key domain.IssueKey) { notified = append(notified, key) })
	handler := socket.NewRelateHandler(rel)

	resp := handler(s.Ctx, socket.Request{Verb: socket.VerbRelate, Key: "ACM-10", Text: "related", After: []string{"ACM-9"}})
	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Empty(notified)

	resp = handler(s.Ctx, socket.Request{Verb: socket.VerbRelate, Key: "ACM-10", Text: "blocked-by", After: []string{"ACM-9"}})
	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal([]domain.IssueKey{"ACM-10"}, notified)
}
