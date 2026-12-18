package tests

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type boardWatchFakes struct {
	issues    map[string][]linear.BoardIssue
	runs      map[domain.IssueKey]domain.Run
	waits     []domain.Wait
	started   []domain.IssueKey
	startErrs map[domain.IssueKey]error
}

func (f *boardWatchFakes) UnstartedIssues(_ context.Context, teamKey string) ([]linear.BoardIssue, error) {
	return f.issues[teamKey], nil
}

func (f *boardWatchFakes) FindByKey(_ context.Context, key domain.IssueKey) (domain.Run, error) {
	if r, ok := f.runs[key]; ok {
		return r, nil
	}
	return domain.Run{}, domain.ErrNotFound
}

func (f *boardWatchFakes) ListOpen(context.Context) ([]domain.Wait, error) {
	return f.waits, nil
}

func (f *boardWatchFakes) StartIssue(_ context.Context, key domain.IssueKey) error {
	if err := f.startErrs[key]; err != nil {
		return err
	}
	f.started = append(f.started, key)
	if f.runs == nil {
		f.runs = map[domain.IssueKey]domain.Run{}
	}
	f.runs[key] = domain.Run{IssueKey: key, Phase: "todo"}
	return nil
}

func TestBoardWatch_StartsUnblockedBacklogAndTodoIssuesInSchedulingOrder(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	fakes := &boardWatchFakes{
		issues: map[string][]linear.BoardIssue{
			"ACM": {
				{Key: "ACM-30", Project: "app", StateType: linear.StateBacklog, Priority: 3, CreatedAt: base.Add(-1 * time.Hour)},
				{Key: "ACM-20", Project: "app", StateType: linear.StateUnstarted, Priority: 3, CreatedAt: base.Add(-3 * time.Hour)},
				{Key: "ACM-25", Project: "app", StateType: linear.StateBacklog, Priority: 1, CreatedAt: base.Add(-30 * time.Minute)},
				{Key: "ACM-40", Project: "site", StateType: linear.StateBacklog, Priority: 0, CreatedAt: base},
				{Key: "ACM-50", Project: "app", StateType: linear.StateBacklog, Priority: 1, CreatedAt: base.Add(-4 * time.Hour), Blockers: []linear.IssueRef{{Key: "ACM-1", StateType: "started"}}},
				{Key: "ACM-51", Project: "app", StateType: linear.StateUnstarted, Priority: 1, CreatedAt: base.Add(-4 * time.Hour), Blockers: []linear.IssueRef{{Key: "ACM-2", StateType: linear.StateCanceled}}},
				{Key: "ACM-52", Project: "app", StateType: linear.StateBacklog, Priority: 2, CreatedAt: base.Add(-2 * time.Hour), Blockers: []linear.IssueRef{{Key: "ACM-3", StateType: linear.StateCompleted}}},
				{Key: "ACM-60", Project: "app", StateType: linear.StateBacklog, Priority: 1, CreatedAt: base.Add(-5 * time.Hour)},
				{Key: "ACM-61", Project: "app", StateType: linear.StateUnstarted, Priority: 1, CreatedAt: base.Add(-5 * time.Hour)},
				{Key: "ACM-70", Project: "other", StateType: linear.StateUnstarted, Priority: 1, CreatedAt: base.Add(-5 * time.Hour)},
			},
		},
		runs: map[domain.IssueKey]domain.Run{
			"ACM-60": {IssueKey: "ACM-60", Phase: "done", EndedAt: base},
		},
		waits: []domain.Wait{
			{IssueKey: "ACM-61", After: []domain.IssueKey{"ACM-1"}},
		},
	}
	now := base
	watch := usecase.NewBoardWatch(usecase.BoardWatchData{
		Linear:  fakes,
		Runs:    fakes,
		Waits:   fakes,
		Starter: fakes,
		Projects: []config.Project{
			{SlackChannel: "app", LinearTeam: "ACM", LinearProject: "app", Priority: domain.ProjectNormal},
			{SlackChannel: "site", LinearTeam: "ACM", LinearProject: "site", Priority: domain.ProjectHighest},
		},
		Tick: time.Minute,
		Now:  func() time.Time { return now },
	})

	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, []domain.IssueKey{"ACM-40", "ACM-25", "ACM-52", "ACM-20", "ACM-30"}, fakes.started)

	fakes.started = nil
	fakes.issues["ACM"][4].Blockers[0].StateType = linear.StateCompleted
	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, []domain.IssueKey{"ACM-50"}, fakes.started)
}

func TestBoardWatch_FailedStartRespectsRetryCooldown(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	now := base
	fakes := &boardWatchFakes{
		issues: map[string][]linear.BoardIssue{
			"ACM": {
				{Key: "ACM-80", Project: "app", StateType: linear.StateBacklog, CreatedAt: base},
			},
		},
		startErrs: map[domain.IssueKey]error{
			"ACM-80": errors.New("repo not ready"),
		},
	}
	watch := usecase.NewBoardWatch(usecase.BoardWatchData{
		Linear:        fakes,
		Runs:          fakes,
		Waits:         fakes,
		Starter:       fakes,
		Projects:      []config.Project{{SlackChannel: "app", LinearTeam: "ACM", LinearProject: "app"}},
		Tick:          time.Minute,
		RetryCooldown: 10 * time.Minute,
		Now:           func() time.Time { return now },
	})

	require.NoError(t, watch.Tick(t.Context()))
	require.Empty(t, fakes.started)

	delete(fakes.startErrs, "ACM-80")
	now = now.Add(9 * time.Minute)
	require.NoError(t, watch.Tick(t.Context()))
	require.Empty(t, fakes.started)

	now = now.Add(time.Minute)
	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, []domain.IssueKey{"ACM-80"}, fakes.started)
}
