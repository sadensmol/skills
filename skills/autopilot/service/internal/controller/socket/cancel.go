package socket

import (
	"context"
	"errors"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

// ICancel cancels a run on the owner's verb.
type ICancel interface {
	CancelRun(ctx context.Context, key domain.IssueKey) error
}

// IResume takes a blocked run out of the block on the owner's verb.
type IResume interface {
	Resume(ctx context.Context, key domain.IssueKey) error
}

// IFinish ends a run that changes no code.
type IFinish interface {
	Finish(ctx context.Context, key domain.IssueKey) error
}

// NewFinishHandler ends a run that changes no code; the worktree stays.
func NewFinishHandler(f IFinish) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := f.Finish(ctx, domain.IssueKey(req.Key)); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot finish: %v", err)}
		}
		return Response{}
	}
}

// NewCancelHandler cancels a run; the worktree stays.
func NewCancelHandler(c ICancel) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := c.CancelRun(ctx, domain.IssueKey(req.Key)); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot cancel: %v", err)}
		}
		return Response{}
	}
}

// NewResumeHandler resumes a blocked run.
func NewResumeHandler(r IResume) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := r.Resume(ctx, domain.IssueKey(req.Key)); err != nil {
			if errors.Is(err, usecase.ErrLaneBusy) { return Response{Code: CodePaused, Error: err.Error()} }
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot resume: %v", err)}
		}
		return Response{}
	}
}
