package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type ISwitchHarness interface {
	Switch(ctx context.Context, d usecase.SwitchHarnessData) (usecase.SwitchHarnessResult, error)
}

func NewSwitchHarnessHandler(s ISwitchHarness) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		res, err := s.Switch(ctx, usecase.SwitchHarnessData{
			Key:      domain.IssueKey(req.Key),
			To:       req.To,
			Provider: req.Provider,
			Model:    req.Model,
			Auto:     req.Auto,
			Phase:    req.Phase,
			Trigger:  req.Trigger,
			Reason:   req.Reason,
		})
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot switch harness: %v", err)}
		}
		return Response{Output: res.Message}
	}
}
