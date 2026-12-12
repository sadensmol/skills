package socket

import (
	"context"
	"encoding/json"
	"github.com/sadensmol/autopilot/internal/domain"
)

type IPostDeploy interface {
	List() ([]domain.PostDeploy, error)
	Done(id string) error
}

func NewPostDeployHandler(handoffs IPostDeploy, done bool) HandlerFunc {
	return func(_ context.Context, req Request) Response {
		if done {
			if err := handoffs.Done(req.Key); err != nil { return Response{Code: CodeError, Error: err.Error()} }
			return Response{Output: "post-deploy handoff acknowledged after delivery"}
		}
		events, err := handoffs.List()
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		body, err := json.Marshal(events)
		if err != nil { return Response{Code: CodeError, Error: err.Error()} }
		return Response{Output: string(body)}
	}
}
