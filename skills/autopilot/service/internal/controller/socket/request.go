package socket

import (
	"context"
	"fmt"
	"strings"

	"github.com/sadensmol/autopilot/internal/linear"
)

// IRequests takes the control room's decision on one owner message: a question, a test or work.
type IRequests interface {
	DecideAnswer(ctx context.Context, id int64, answer string) error
	DecideTest(ctx context.Context, id int64, repo string) error
	DecideIssue(ctx context.Context, id int64, title string) error
	DecideDuplicate(ctx context.Context, id int64, key, info string) error
}

// IOpenIssues lists the open issues of the project of a request or test reply.
type IOpenIssues interface {
	OpenIssues(ctx context.Context, id int64) ([]linear.Issue, error)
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

// NewRequestDuplicateHandler adds the message to the open issue Key that it repeats; Text is what it adds.
func NewRequestDuplicateHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := r.DecideDuplicate(ctx, req.ID, req.Key, req.Text); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot add it to %s: %v", req.Key, err)}
		}
		return Response{}
	}
}

// NewOpenIssuesHandler prints one line per open issue: key, status and title, separated by tabs.
func NewOpenIssuesHandler(r IOpenIssues) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		issues, err := r.OpenIssues(ctx, req.ID)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot list the open issues: %v", err)}
		}
		var out strings.Builder
		for _, issue := range issues {
			fmt.Fprintf(&out, "%s\t%s\t%s\n", issue.Key, issue.State, issue.Title)
		}
		return Response{Output: strings.TrimRight(out.String(), "\n")}
	}
}
