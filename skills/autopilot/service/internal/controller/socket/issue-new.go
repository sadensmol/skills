package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/usecase"
)

// INewIssue creates an issue in a registered project with no Slack request.
type INewIssue interface {
	NewIssue(ctx context.Context, project, title, body string) (linear.Issue, error)
}

// IRelation marks how two issues belong together.
type IRelation interface {
	Set(ctx context.Context, d usecase.RelationData) error
}

// NewIssueNewHandler creates the issue, relates it to Related, makes After block it and answers its key and URL. It
// starts no run: the control room starts it with start.
func NewIssueNewHandler(n INewIssue, r IRelation) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		issue, err := n.NewIssue(ctx, req.Project, req.Text, req.Body)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot create the issue: %v", err)}
		}
		relations := make([]usecase.RelationData, 0, len(req.Related)+len(req.After))
		for _, k := range req.Related {
			relations = append(relations, usecase.RelationData{Key: domain.IssueKey(issue.Key), Kind: usecase.RelationRelated, Other: domain.IssueKey(k)})
		}
		for _, k := range req.After {
			relations = append(relations, usecase.RelationData{Key: domain.IssueKey(issue.Key), Kind: usecase.RelationBlockedBy, Other: domain.IssueKey(k)})
		}
		for _, d := range relations {
			if err := r.Set(ctx, d); err != nil {
				return Response{Code: CodeError, Error: fmt.Sprintf("created %s %s, then failed: %v", issue.Key, issue.URL, err)}
			}
		}
		return Response{Output: fmt.Sprintf("%s %s; not started: run autopilot start %s", issue.Key, issue.URL, issue.Key)}
	}
}
