package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
)

// IStart starts a run on an existing issue.
type IStart interface {
	StartIssue(ctx context.Context, key domain.IssueKey) error
}

// NewStartHandler starts a run on the issue of Key in the channel of its project.
func NewStartHandler(s IStart) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := s.StartIssue(ctx, domain.IssueKey(req.Key)); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot start: %v", err)}
		}
		return Response{Output: fmt.Sprintf("started %s", req.Key)}
	}
}
