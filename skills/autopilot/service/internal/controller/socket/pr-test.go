package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type IPRTestControl interface {
	Start(ctx context.Context, key domain.IssueKey, repo string) (usecase.TestState, error)
	StopCurrent(ctx context.Context) (bool, error)
}

func NewPRTestHandler(t IPRTestControl) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Key == "" || req.Repo == "" {
			return Response{Code: CodeError, Error: "pr-test needs a run key and repo"}
		}
		state, err := t.Start(ctx, domain.IssueKey(req.Key), req.Repo)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		output := fmt.Sprintf("PR preview %s for %s/%s: %s", state.Phase, req.Key, req.Repo, state.Detail)
		if state.URL != "" {
			output = fmt.Sprintf("%s; app %s", output, state.URL)
		}
		return Response{Output: output}
	}
}

func NewTestStopHandler(t IPRTestControl) HandlerFunc {
	return func(ctx context.Context, _ Request) Response {
		stopped, err := t.StopCurrent(ctx)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		if !stopped {
			return Response{Output: "no test holds the device slot"}
		}
		return Response{Output: "stopped the current owner's test; device slot released"}
	}
}
