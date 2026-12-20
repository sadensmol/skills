package socket

import (
	"context"
	"encoding/json"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

func NewProofMigrationHandler(g *usecase.Gate) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		var value any
		var err error
		switch req.Verb {
		case VerbProofMigrationState:
			value, err = g.ProofMigrationState(ctx, usecase.ProofMigrationStateData{Key: domain.IssueKey(req.Key), Repo: req.Repo, Receipt: req.Receipt})
		case VerbProofMigrationReserve:
			value, err = g.ReserveProofMigration(ctx, usecase.ReserveProofMigrationData{Key: domain.IssueKey(req.Key), Repo: req.Repo, Receipt: req.Receipt, Authorization: req.Authorization, QAAudit: req.QAAudit, ReviewerAudit: req.ReviewerAudit})
		case VerbProofMigrationAccept:
			value, err = g.AcceptProofMigration(ctx, usecase.AcceptProofMigrationData{Key: domain.IssueKey(req.Key), Repo: req.Repo, Generation: req.Generation, SHA: req.SHA, Proposal: req.File, QAAudit: req.QAAudit, ReviewerAudit: req.ReviewerAudit})
		case VerbProofMigrationReview:
			value, err = g.ReviewProofMigration(ctx, usecase.ReviewProofMigrationData{Key: domain.IssueKey(req.Key), Repo: req.Repo, Generation: req.Generation, Report: req.Review, Verdict: req.Verdict})
		default:
			return Response{Code: CodeError, Error: "unknown ordinary-proof migration command"}
		}
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		body, err := json.Marshal(value)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		return Response{Output: string(body)}
	}
}
