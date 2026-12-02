package socket

import (
	"context"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
)

// ISubtask creates a child issue under the issue of a run.
type ISubtask interface {
	Subtask(ctx context.Context, key domain.IssueKey, title, body string) (linear.Issue, error)
}

// NewSubtaskHandler creates a child issue with the title in Text and the description in Body. It answers the new
// issue's key and URL.
func NewSubtaskHandler(s ISubtask) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		issue, err := s.Subtask(ctx, domain.IssueKey(req.Key), req.Text, req.Body)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		return Response{Output: issue.Key + " " + issue.URL}
	}
}
