package socket

import (
	"context"
	"fmt"
	"strings"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

// IPriority sets the priority of a run.
type IPriority interface {
	Set(ctx context.Context, key domain.IssueKey, priority domain.Priority) error
}

// NewPriorityHandler sets the priority of the run of Key to the level in Text.
func NewPriorityHandler(p IPriority) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		priority, err := domain.ParsePriority(req.Text)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot set the priority: %v", err)}
		}
		if err := p.Set(ctx, domain.IssueKey(req.Key), priority); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("cannot set the priority: %v", err)}
		}
		return Response{Output: fmt.Sprintf("%s priority %s", req.Key, priority)}
	}
}

// IProjectPriorities reads and sets the project priorities.
type IProjectPriorities interface {
	Priorities() []config.ProjectLevel
	SetPriority(channel string, priority domain.ProjectPriority) error
}

// NewProjectPriorityHandler lists each project with its priority, one line each; with Key and Text it first sets
// the priority of project Key to the level in Text.
func NewProjectPriorityHandler(projects IProjectPriorities) HandlerFunc {
	return func(_ context.Context, req Request) Response {
		if req.Key != "" {
			priority, err := domain.ParseProjectPriority(req.Text)
			if err == nil {
				err = projects.SetPriority(req.Key, priority)
			}
			if err != nil {
				return Response{Code: CodeError, Error: fmt.Sprintf("cannot set the project priority: %v", err)}
			}
		}
		var b strings.Builder
		for _, p := range projects.Priorities() {
			fmt.Fprintf(&b, "%s\t%s\n", p.Project, p.Priority)
		}
		return Response{Output: b.String()}
	}
}
