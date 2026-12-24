package socket

import (
	"context"
	"fmt"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/usecase"
)

// IRequests takes the control room's decision on one owner message: a question, a test or work.
type IRequests interface {
	DecideAnswer(ctx context.Context, id int64, answer string) error
	DecideTest(ctx context.Context, id int64, repo string) error
	DecideIssue(ctx context.Context, id int64, d usecase.IssueDecision) (domain.IntakeIssue, error)
	RequestIssues(ctx context.Context, id int64, word string) ([]linear.IssueRef, error)
	IssueDetails(ctx context.Context, key domain.IssueKey) (linear.Issue, []linear.IssueRef, error)
	ReopenRequest(ctx context.Context, link string) error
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

func NewRequestTestRetryHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Text != "" {
			return Response{Code: CodeError, Error: "caller-supplied retry start times are not accepted"}
		}
		bound, ok := r.(interface {
			RetryFailedTest(context.Context, string, string) error
		})
		if !ok {
			return Response{Code: CodeError, Error: "retry is disabled until durable original-attempt and stop authorization is available"}
		}
		if err := bound.RetryFailedTest(ctx, req.ThreadTS, req.Repo); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot retry the test: %v", err)}
		}
		return Response{Output: "retrying the original authorized test; its original one-hour deadline is unchanged"}
	}
}

// NewRequestIssueHandler creates an issue of the message, with Text as its title. It starts its run, or makes it wait
// for the issues in After. More keeps the request open for another issue.
func NewRequestIssueHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		after := make([]domain.IssueKey, 0, len(req.After))
		for _, k := range req.After {
			after = append(after, domain.IssueKey(k))
		}
		issue, err := r.DecideIssue(ctx, req.ID, usecase.IssueDecision{Title: req.Text, After: after, More: req.More, Say: req.Say})
		if err != nil {
			if issue.Key != "" {
				return Response{Code: CodeError, Error: fmt.Sprintf("created %s, then failed: %v", issue.Key, err)}
			}
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot create the issue: %v", err)}
		}
		if issue.Key == "" {
			return Response{Output: "no issue created: the project is not ready, the thread says why"}
		}
		if len(after) > 0 {
			return Response{Output: fmt.Sprintf("created %s; it waits for %s", issue.Key, strings.Join(req.After, ", "))}
		}
		return Response{Output: fmt.Sprintf("created %s; its run started", issue.Key)}
	}
}

// NewRequestIssuesHandler lists the issues of the request's project that are not canceled: key, status and title.
func NewRequestIssuesHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		issues, err := r.RequestIssues(ctx, req.ID, req.Text)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot list the issues: %v", err)}
		}
		var b strings.Builder
		for _, issue := range issues {
			fmt.Fprintf(&b, "%s\t%s\t%s\n", issue.Key, issue.State, issue.Title)
		}
		return Response{Output: b.String()}
	}
}

// NewIssueHandler shows an issue: its title, status, link, blockers and description.
func NewIssueHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		issue, blockers, err := r.IssueDetails(ctx, domain.IssueKey(req.Key))
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot show the issue: %v", err)}
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s: %s\nStatus: %s\nURL: %s\n", issue.Key, issue.Title, issue.State, issue.URL)
		for _, blocker := range blockers {
			fmt.Fprintf(&b, "Blocked by: %s (%s) %s\n", blocker.Key, blocker.State, blocker.Title)
		}
		fmt.Fprintf(&b, "Description (data):\n%s\n", issue.Description)
		b.WriteString(linear.LinkedProjectsMarkdown(issue.Projects))
		return Response{Output: b.String()}
	}
}

// NewRequestReopenHandler hands the message of the Slack link URL to the control room again.
func NewRequestReopenHandler(r IRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := r.ReopenRequest(ctx, req.URL); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot reopen the request: %v", err)}
		}
		return Response{}
	}
}
