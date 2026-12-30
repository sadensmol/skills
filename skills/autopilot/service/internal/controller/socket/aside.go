package socket

import (
	"context"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// IAsides sets runs aside and takes them back.
type IAsides interface {
	SetAside(ctx context.Context, key domain.IssueKey, until time.Time, reason string) error
	EndAside(ctx context.Context, key domain.IssueKey, why string, wake bool) (bool, error)
}

// NewAsideHandler sets a run aside for req.For, or until the owner replies when it is empty.
func NewAsideHandler(asides IAsides, now func() time.Time) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		var until time.Time
		if req.For != "" {
			d, err := time.ParseDuration(req.For)
			if err != nil {
				return Response{Code: CodeError, Error: fmt.Sprintf("aside %s: --for %q is not a duration", req.Key, req.For)}
			}
			until = now().Add(d)
		}
		if err := asides.SetAside(ctx, domain.IssueKey(req.Key), until, req.Text); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("aside %s: %v", req.Key, err)}
		}
		if until.IsZero() {
			return Response{Output: fmt.Sprintf("%s set aside until the owner replies", req.Key)}
		}
		return Response{Output: fmt.Sprintf("%s set aside until %s", req.Key, until.UTC().Format(time.RFC3339))}
	}
}

// NewAsideEndHandler takes a run set aside back into the schedule and wakes it.
func NewAsideEndHandler(asides IAsides) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		ended, err := asides.EndAside(ctx, domain.IssueKey(req.Key), "the control room took it back", true)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("aside-end %s: %v", req.Key, err)}
		}
		if !ended {
			return Response{Code: CodeError, Error: fmt.Sprintf("aside-end %s: the run is not set aside", req.Key)}
		}
		return Response{Output: fmt.Sprintf("%s is back in the schedule", req.Key)}
	}
}
