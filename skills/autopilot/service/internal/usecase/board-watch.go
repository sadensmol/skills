package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
)

const boardRetryCooldown = 10 * time.Minute

type IBoardWatchLinear interface {
	UnstartedIssues(ctx context.Context, teamKey string) ([]linear.BoardIssue, error)
}

type IBoardWatchRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
}

type IBoardWatchStarter interface {
	StartIssue(ctx context.Context, key domain.IssueKey) error
}

type BoardWatchData struct {
	Linear        IBoardWatchLinear
	Runs          IBoardWatchRuns
	Waits         IBoardWaits
	Starter       IBoardWatchStarter
	Projects      []config.Project
	Priorities    IControlProjects
	Tick          time.Duration
	RetryCooldown time.Duration
	Now           func() time.Time
	Sleep         func(ctx context.Context, d time.Duration) error
}

// BoardWatch polls served Linear teams for unstarted (Backlog or Todo) issues with no open or canceled blockers,
// no existing run, and no open wait, and starts them in scheduling order.
type BoardWatch struct {
	d           BoardWatchData
	mu          sync.Mutex
	failedUntil map[string]time.Time
}

func NewBoardWatch(d BoardWatchData) *BoardWatch {
	if d.RetryCooldown <= 0 {
		d.RetryCooldown = boardRetryCooldown
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &BoardWatch{
		d:           d,
		failedUntil: map[string]time.Time{},
	}
}

func (w *BoardWatch) Run(ctx context.Context) error {
	for {
		if err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("board watch failed")
		}
		if err := w.d.Sleep(ctx, w.d.Tick); err != nil {
			return err
		}
	}
}

func (w *BoardWatch) Tick(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.d.Now()
	for k, until := range w.failedUntil {
		if !now.Before(until) {
			delete(w.failedUntil, k)
		}
	}
	openWaits, err := w.d.Waits.ListOpen(ctx)
	if err != nil {
		return fmt.Errorf("cannot list open waits: %w", err)
	}
	waitingKeys := map[string]bool{}
	for _, wait := range openWaits {
		waitingKeys[strings.ToUpper(string(wait.IssueKey))] = true
	}
	teams := w.teams()
	type candidate struct {
		issue   linear.BoardIssue
		project config.Project
	}
	seenKeys := map[string]bool{}
	var candidates []candidate
	for _, team := range teams {
		issues, err := w.d.Linear.UnstartedIssues(ctx, team)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot list unstarted issues of team %s", team)
			continue
		}
		for _, issue := range issues {
			upper := strings.ToUpper(issue.Key)
			if upper == "" || seenKeys[upper] || waitingKeys[upper] {
				continue
			}
			if issue.StateType != linear.StateBacklog && issue.StateType != linear.StateUnstarted {
				continue
			}
			if until, ok := w.failedUntil[upper]; ok && now.Before(until) {
				continue
			}
			if !allBlockersDone(issue.Blockers) {
				continue
			}
			project, ok := w.matchProject(issue.Key, issue.Project)
			if !ok {
				continue
			}
			_, err := w.d.Runs.FindByKey(ctx, domain.IssueKey(issue.Key))
			if err == nil {
				continue
			}
			if !errors.Is(err, domain.ErrNotFound) {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot check existing run for %s", issue.Key)
				continue
			}
			seenKeys[upper] = true
			candidates = append(candidates, candidate{issue: issue, project: project})
		}
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		pa := w.projectPriority(a.project)
		pb := w.projectPriority(b.project)
		switch {
		case pa.Before(pb):
			return -1
		case pb.Before(pa):
			return 1
		case domain.Priority(a.issue.Priority).Before(domain.Priority(b.issue.Priority)):
			return -1
		case domain.Priority(b.issue.Priority).Before(domain.Priority(a.issue.Priority)):
			return 1
		}
		if a.issue.CreatedAt.IsZero() != b.issue.CreatedAt.IsZero() {
			if a.issue.CreatedAt.IsZero() {
				return 1
			}
			return -1
		}
		if age := a.issue.CreatedAt.Compare(b.issue.CreatedAt); age != 0 {
			return age
		}
		return strings.Compare(a.issue.Key, b.issue.Key)
	})
	for _, c := range candidates {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		upper := strings.ToUpper(c.issue.Key)
		if err := w.d.Starter.StartIssue(ctx, domain.IssueKey(c.issue.Key)); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot auto-start board issue %s", c.issue.Key)
			w.failedUntil[upper] = now.Add(w.d.RetryCooldown)
			continue
		}
		delete(w.failedUntil, upper)
		log.Info().Ctx(ctx).Msgf("auto-started unstarted board issue %s (%s)", c.issue.Key, c.project.SlackChannel)
	}
	return nil
}

func (w *BoardWatch) teams() []string {
	seen := map[string]bool{}
	teams := make([]string, 0, len(w.d.Projects))
	for _, p := range w.d.Projects {
		upper := strings.ToUpper(p.LinearTeam)
		if upper == "" || seen[upper] {
			continue
		}
		seen[upper] = true
		teams = append(teams, p.LinearTeam)
	}
	return teams
}

func (w *BoardWatch) matchProject(key, linearProject string) (config.Project, bool) {
	team, _, _ := strings.Cut(key, "-")
	var fallback *config.Project
	for i := range w.d.Projects {
		p := w.d.Projects[i]
		if !strings.EqualFold(p.LinearTeam, team) {
			continue
		}
		if p.LinearProject != "" && strings.EqualFold(p.LinearProject, linearProject) {
			return p, true
		}
		if p.LinearProject == "" && fallback == nil {
			fallback = &p
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return config.Project{}, false
}

func (w *BoardWatch) projectPriority(p config.Project) domain.ProjectPriority {
	if w.d.Priorities != nil {
		if live, ok := w.d.Priorities.Project(p.SlackChannel); ok {
			return live.Priority
		}
	}
	return p.Priority
}

func allBlockersDone(blockers []linear.IssueRef) bool {
	for _, b := range blockers {
		if !b.Done() {
			return false
		}
	}
	return true
}
