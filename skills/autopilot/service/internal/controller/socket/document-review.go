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
			return Response{Output: "owner approved the current local draft and images; publication check passed"}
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
