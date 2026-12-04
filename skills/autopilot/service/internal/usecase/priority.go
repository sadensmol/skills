package usecase

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
)

type IPriorityLinear interface {
	IssueByKey(ctx context.Context, key string) (linear.Issue, error)
	SetPriority(ctx context.Context, issueID string, priority int) error
}

type IPriorityRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	SetPriority(ctx context.Context, key domain.IssueKey, priority domain.Priority, now time.Time) error
}

type RunPriorityData struct {
	Linear IPriorityLinear
	Runs   IPriorityRuns
	Now    func() time.Time
}

// RunPriority sets the priority of a run's issue in Linear and on the run, so the QA lane order changes at once.
type RunPriority struct {
	d RunPriorityData
}

func NewRunPriority(d RunPriorityData) *RunPriority {
	return &RunPriority{d: d}
}

func (p *RunPriority) Set(ctx context.Context, key domain.IssueKey, priority domain.Priority) error {
	if !issueKeyPattern.MatchString(string(key)) {
		return fmt.Errorf("%q is not an issue key", key)
	}
	run, err := p.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return fmt.Errorf("run %s has ended", key)
	}
	issue, err := p.d.Linear.IssueByKey(ctx, string(key))
	if err != nil {
		return fmt.Errorf("cannot read issue %s: %w", key, err)
	}
	if err := p.d.Linear.SetPriority(ctx, issue.ID, int(priority)); err != nil {
		return fmt.Errorf("cannot set the linear priority of %s: %w", key, err)
	}
	if err := p.d.Runs.SetPriority(ctx, key, priority, p.d.Now()); err != nil {
		return fmt.Errorf("cannot store the priority of run %s: %w", key, err)
	}
	log.Info().Ctx(ctx).Msgf("run %s priority set to %s by the control room", key, priority)
	return nil
}
