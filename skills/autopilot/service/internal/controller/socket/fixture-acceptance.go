package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

func NewFixtureHandler(g *usecase.Gate) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		proof, err := g.AcceptFixture(ctx, usecase.FixtureAcceptanceData{Key: domain.IssueKey(req.Key), Repo: req.Repo, SHA: req.SHA, Before: req.Before, QAAudit: req.QAAudit, ReviewerAudit: req.ReviewerAudit, Generation:req.Generation})
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		return Response{Output: fmt.Sprintf("fixture-migration acceptance checkpoint at %s on untouched baseline %s; no assertion-red proof; service receipt %s", proof.TestsSHA, proof.BaseSHA, proof.CriteriaTests[len(proof.CriteriaTests)-1].Fixture.Receipt)}
	}
}

func NewFixtureGenerationHandler(g *usecase.Gate) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		var generation domain.FixtureGeneration
		var err error
		switch req.Verb {
		case VerbFixtureReplace:
			generation, err = g.ReplaceFixture(ctx, usecase.ReplaceFixtureData{Key:domain.IssueKey(req.Key), Repo:req.Repo, Receipt:req.Receipt, Review:req.Review})
		case VerbFixturePrepare:
			generation, err = g.PrepareFixture(ctx, domain.IssueKey(req.Key), req.Repo, req.Generation)
		case VerbFixtureReview:
			generation, err = g.ReviewFixture(ctx, usecase.FixtureReviewData{Key:domain.IssueKey(req.Key), Repo:req.Repo, Generation:req.Generation, Report:req.Review, Verdict:req.Verdict})
		default:
			return Response{Code:CodeError, Error:"unknown fixture lifecycle command"}
		}
		if err != nil { return Response{Code:CodeError, Error:err.Error()} }
		return Response{Output:fmt.Sprintf("fixture generation %s %s; pinned baseline %s; branch %s; full-review verdict %s", generation.ID, generation.Stage, generation.Before, generation.Branch, generation.Outcome)}
	}
}
