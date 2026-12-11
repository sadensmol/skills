package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

// NewRelateHandler marks the issue of Key as Text (blocked-by or related) the one issue in After.
func NewRelateHandler(relation *usecase.Relation) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if len(req.After) != 1 {
			return Response{Code: CodeError, Error: "cannot relate: one other issue is needed"}
		}
		other := req.After[0]
		if err := relation.Set(ctx, usecase.RelationData{Key: domain.IssueKey(req.Key), Kind: req.Text, Other: domain.IssueKey(other)}); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot relate: %v", err)}
		}
		return Response{Output: fmt.Sprintf("%s %s %s", req.Key, req.Text, other)}
	}
}
