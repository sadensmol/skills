package socket

import (
	"context"
	"encoding/json"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type IManualPolicy interface {
	RefreshManualPolicy(ctx context.Context, d usecase.ManualPolicyRefreshData) (usecase.ManualPolicyRefreshResult, error)
}

func NewManualPolicyHandler(g IManualPolicy) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" || req.Repo == "" || req.SHA == "" || req.Text == "" {
			return Response{Code: CodeError, Error: "manual policy refresh needs a run key, repo, HEAD and explicit reason"}
		}
		result, err := g.RefreshManualPolicy(ctx, usecase.ManualPolicyRefreshData{Key: domain.IssueKey(req.Key), Repo: req.Repo, SHA: req.SHA, Reason: req.Text, Receipt: req.Body,
			OwnerAsk: domain.AskID(req.ID), QAProposal: req.QAAudit, Corrections: req.File})
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		body, err := json.Marshal(result)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		return Response{Output: string(body)}
	}
}
