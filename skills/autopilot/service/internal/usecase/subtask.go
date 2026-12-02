package usecase

import (
	"context"
	"fmt"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
)

// ISubtaskLinear is the part of the Linear client that a child issue uses.
type ISubtaskLinear interface {
	IssuePlacement(ctx context.Context, key string) (linear.Placement, error)
	CreateIssue(ctx context.Context, d linear.CreateIssueData) (linear.Issue, error)
}

// ISubtaskRuns is the part of the run store that a child issue uses.
type ISubtaskRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
}

type SubtaskerData struct {
	Linear ISubtaskLinear
	Runs   ISubtaskRuns
}

// Subtasker creates a child issue under the issue of a live run, in the team and the project of that issue.
type Subtasker struct {
	d SubtaskerData
}

func NewSubtasker(d SubtaskerData) *Subtasker {
	return &Subtasker{d: d}
}

// Subtask fails for an empty title and for an unknown or ended run. It returns the new issue.
func (s *Subtasker) Subtask(ctx context.Context, key domain.IssueKey, title, body string) (linear.Issue, error) {
	if strings.TrimSpace(title) == "" {
		return linear.Issue{}, fmt.Errorf("the title of the child issue of %s is empty", key)
	}
	run, err := s.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return linear.Issue{}, fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return linear.Issue{}, fmt.Errorf("run %s has ended", key)
	}
	parent, err := s.d.Linear.IssuePlacement(ctx, string(key))
	if err != nil {
		return linear.Issue{}, fmt.Errorf("cannot read issue %s: %w", key, err)
	}
	issue, err := s.d.Linear.CreateIssue(ctx, linear.CreateIssueData{
		TeamID:      parent.TeamID,
		ProjectID:   parent.ProjectID,
		ParentID:    parent.IssueID,
		Title:       title,
		Description: body,
	})
	if err != nil {
		return linear.Issue{}, fmt.Errorf("cannot create a child issue of %s: %w", key, err)
	}
	return issue, nil
}
