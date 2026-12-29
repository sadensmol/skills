package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
)

// IPROpen records the PR of a run and posts the manual checklists.
type IPROpen interface {
	Open(ctx context.Context, key domain.IssueKey, prURL string) error
	Manual(ctx context.Context, key domain.IssueKey, checklist string) error
	Reworked(ctx context.Context, key domain.IssueKey, prURL, summary string) error
}

// IFixMerge merges a fix PR of the default branch once its checks are green.
type IFixMerge interface {
	Merge(ctx context.Context, key domain.IssueKey, prURL string) error
}

type IPublicationRequests interface {
	Request(ctx context.Context, key domain.IssueKey, repo, sha string) error
}

type ICardReconciliation interface {
	Reconcile(ctx context.Context, key domain.IssueKey) (string, error)
	Repair(ctx context.Context, key domain.IssueKey) (string, error)
	Diagnose(ctx context.Context, key domain.IssueKey) (string, error)
}

func NewCardReconciliationHandler(cards ICardReconciliation) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" {
			return Response{Code: CodeError, Error: "cards-reconcile requires an ended run key"}
		}
		if req.Text == "diagnose" {
			output, err := cards.Diagnose(ctx, domain.IssueKey(req.Key))
			if err != nil {
				return Response{Code: CodeError, Error: err.Error()}
			}
			return Response{Output: output}
		}
		output, err := cards.Reconcile(ctx, domain.IssueKey(req.Key))
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		return Response{Output: output}
	}
}

func NewMergeRequestHandler(merger IPublicationRequests) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" || req.Repo == "" || req.SHA == "" { return Response{Code: CodeError, Error: "merge requires a run, registered repo and authorized head SHA"} }
		if err := merger.Request(ctx, domain.IssueKey(req.Key), req.Repo, req.SHA); err != nil { return Response{Code: CodeError, Error: err.Error()} }
		return Response{Output: "publication request processed by the existing PR merge workflow; inspect the PR and deploy result"}
	}
}

// IStackBase names the base branch of a run's new PR.
type IStackBase interface {
	Base(ctx context.Context, key domain.IssueKey, repo string) (string, error)
}

// NewStackBaseHandler answers with the base branch of a run's new PR.
func NewStackBaseHandler(s IStackBase) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		line, err := s.Base(ctx, domain.IssueKey(req.Key), req.Repo)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot name the stack base: %v", err)}
		}
		return Response{Output: line}
	}
}

// NewPRHandler stores the PR of a run for watching and posts it to the thread.
func NewPRHandler(p IPROpen) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := p.Open(ctx, domain.IssueKey(req.Key), req.URL); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot register the PR: %v", err)}
		}
		return Response{}
	}
}

// NewReworkHandler posts the finished rework of a PR with a new card.
func NewReworkHandler(p IPROpen) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := p.Reworked(ctx, domain.IssueKey(req.Key), req.URL, req.Text); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot post the rework: %v", err)}
		}
		return Response{}
	}
}

// NewManualHandler posts a manual checklist to the thread with a mention of the owner.
func NewManualHandler(p IPROpen) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := p.Manual(ctx, domain.IssueKey(req.Key), req.Body); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot post the checklist: %v", err)}
		}
		return Response{}
	}
}

// NewFixHandler waits for the checks of a fix PR and merges it; it answers when the PR is merged or cannot be.
func NewFixHandler(f IFixMerge) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if err := f.Merge(ctx, domain.IssueKey(req.Key), req.URL); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot merge the fix: %v", err)}
		}
		return Response{Output: fmt.Sprintf("merged %s", req.URL)}
	}
}
