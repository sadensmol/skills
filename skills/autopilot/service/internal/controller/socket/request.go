package socket

import (
	"context"
	"fmt"
)

// IRequests takes the control room's decision on one owner message: a question, a test or work.
type IRequests interface {
	DecideAnswer(ctx context.Context, id int64, answer string) error
	DecideTest(ctx context.Context, id int64, repo string) error
	DecideIssue(ctx context.Context, id int64, title string) error
}

// NewRequestAnswerHandler posts the answer, or the control room's question, in the thread of the message.
func NewRequestAnswerHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := r.DecideAnswer(ctx, req.ID, req.Text); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot answer: %v", err)}
		}
		return Response{}
	}
}

// NewRequestTestHandler starts the default branch test of Repo, or of the one repo with a test when Repo is empty.
func NewRequestTestHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := r.DecideTest(ctx, req.ID, req.Repo); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot start the test: %v", err)}
		}
		return Response{}
	}
}

// NewRequestIssueHandler creates the issue of the message, with Text as its title, and starts its run.
func NewRequestIssueHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := r.DecideIssue(ctx, req.ID, req.Text); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot create the issue: %v", err)}
		}
		return Response{}
	}
}
