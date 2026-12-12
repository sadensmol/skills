package socket

import (
	"context"
	"encoding/json"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type IBugCorrection interface {
	CorrectEndedBug(ctx context.Context, d usecase.BugCorrectionData) (usecase.BugCorrectionResult, error)
}

func NewBugCorrectionHandler(c IBugCorrection) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		result, err := c.CorrectEndedBug(ctx, usecase.BugCorrectionData{Key: domain.IssueKey(req.Key), Source: req.URL, Number: req.ID, Reason: req.Text, Receipt: req.Body})
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		body, err := json.Marshal(result)
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		return Response{Output: string(body)}
	}
}
