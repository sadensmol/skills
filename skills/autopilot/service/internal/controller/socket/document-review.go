package socket

import (
	"context"
	"encoding/json"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type IDocumentReviews interface {
	Start(ctx context.Context, key domain.IssueKey, repo string) (domain.DocumentReview, error)
	State(key domain.IssueKey, repo string) (domain.DocumentReview, error)
}

type ILocalReviews interface {
	Stop(ctx context.Context, key domain.IssueKey, repo string) error
	StartLocal(ctx context.Context, key domain.IssueKey, data usecase.LocalReviewData) (domain.DocumentReview, error)
	RequireLocal(ctx context.Context, key domain.IssueKey, repo, sha string) error
}

type INativeReviewAdoption interface {
	AdoptLocal(ctx context.Context, key domain.IssueKey, data usecase.AdoptLocalReviewData) (domain.DocumentReview, error)
}

type IThreadReviewApproval interface {
	ApproveLocalInThread(ctx context.Context, key domain.IssueKey, data usecase.ThreadApprovalData) (domain.DocumentReview, error)
}

func NewThreadReviewApproveHandler(reviews IThreadReviewApproval) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" || req.Repo == "" || req.SHA == "" || req.ThreadTS == "" {
			return Response{Code: CodeError, Error: "thread approval requires run, repo, local HEAD SHA and the owner's message ts"}
		}
		record, err := reviews.ApproveLocalInThread(ctx, domain.IssueKey(req.Key), usecase.ThreadApprovalData{Repo: req.Repo, SHA: req.SHA, MessageTS: req.ThreadTS})
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		body, err := json.Marshal(record)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		return Response{Output: string(body)}
	}
}

func NewNativeReviewAdoptHandler(reviews INativeReviewAdoption) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" || req.Repo == "" || req.File == "" || req.Body == "" { return Response{Code: CodeError, Error: "native adoption requires run, repo, binding and result paths"} }
		record, err := reviews.AdoptLocal(ctx, domain.IssueKey(req.Key), usecase.AdoptLocalReviewData{Repo: req.Repo, Binding: req.File, Result: req.Body, Reason: req.Text, ExitCode: req.ExitCode})
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		body, err := json.Marshal(record)
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		return Response{Output: string(body)}
	}
}

func NewLocalReviewStopHandler(reviews ILocalReviews) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" || req.Repo == "" { return Response{Code: CodeError, Error: "local-review-stop needs a run key and repo"} }
		if err := reviews.Stop(ctx, domain.IssueKey(req.Key), req.Repo); err != nil { return Response{Code: CodeError, Error: err.Error()} }
		return Response{Output: "local review stopped; saved comments and review state retained"}
	}
}

func NewLocalReviewHandler(reviews ILocalReviews, check bool) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" || req.Repo == "" || req.SHA == "" { return Response{Code: CodeError, Error: "local review needs a run, repo and local HEAD SHA"} }
		if check {
			if err := reviews.RequireLocal(ctx, domain.IssueKey(req.Key), req.Repo, req.SHA); err != nil { return Response{Code: CodeError, Error: err.Error()} }
			return Response{Output: "local publication check passed for the current head and protected change scope"}
		}
		if req.File == "" { return Response{Code: CodeError, Error: "local review needs a repo-relative document file"} }
		record, err := reviews.StartLocal(ctx, domain.IssueKey(req.Key), usecase.LocalReviewData{Repo: req.Repo, File: req.File, SHA: req.SHA})
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		body, err := json.Marshal(record)
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		return Response{Output: string(body)}
	}
}

func NewDocumentReviewHandler(reviews IDocumentReviews, start bool) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" || req.Repo == "" { return Response{Code: CodeError, Error: "document review needs a run key and repo"} }
		var record domain.DocumentReview
		var err error
		if start {
			record, err = reviews.Start(ctx, domain.IssueKey(req.Key), req.Repo)
		} else {
			record, err = reviews.State(domain.IssueKey(req.Key), req.Repo)
		}
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		body, err := json.Marshal(record)
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		return Response{Output: string(body)}
	}
}
