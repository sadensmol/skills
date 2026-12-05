package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
)

// IPriority sets the priority of a run.
type IPriority interface {
	Set(ctx context.Context, key domain.IssueKey, priority domain.Priority) error
}

// NewPriorityHandler sets the priority of the run of Key to the level in Text.
func NewPriorityHandler(p IPriority) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		priority, err := domain.ParsePriority(req.Text)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot set the priority: %v", err)}
		}
		if err := p.Set(ctx, domain.IssueKey(req.Key), priority); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot set the priority: %v", err)}
		}
		return Response{Output: fmt.Sprintf("%s priority %s", req.Key, priority)}
	}
}
