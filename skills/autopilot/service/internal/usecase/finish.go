package usecase

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	doneCardState = "done"
	planningPhase = "planning"
)

// IFinishRuns is the part of the run store that a finish uses.
type IFinishRuns interface {
	ICancelRuns
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
}

type FinisherData struct {
	// Channels copies the general run events to the project's other channels; nil means Slack only.
	Channels IBroadcast
	Registry config.Registry
	Linear   ICancelLinear
	Slack    ICancelSlack
	Runs     IFinishRuns
	Asks     IPRAsks
	Sessions ISessionCloser
	Guard    IRunGuard
	Now      func() time.Time
}

// Finisher ends a run whose work changes no code, such as a story split into child issues: it has no PR whose merge
// would end it. The worktree stays.
type Finisher struct {
	d FinisherData
}

func NewFinisher(d FinisherData) *Finisher {
	return &Finisher{d: d}
}

// Finish ends a run that is still planning and has no PR: Linear and the phase go to done, the thread gets the done
// line, and the sessions close. A run that has ended already changes nothing.
func (f *Finisher) Finish(ctx context.Context, key domain.IssueKey) error {
	run, err := f.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return nil
	}
	if run.Phase != planningPhase {
		return fmt.Errorf("run %s is in phase %s: only a run that changes no code finishes without a PR, in phase %s", key, run.Phase, planningPhase)
	}
	repos, err := f.d.Runs.Repos(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot read the repos of run %s: %w", key, err)
	}
	for _, r := range repos {
		if r.PRURL != "" {
			return fmt.Errorf("run %s has the PR %s: it ends when its PRs are merged or closed", key, r.PRURL)
		}
	}
	// CloseAllForRun takes the run lock itself, so the lock below starts after it
	if err := f.d.Asks.CloseAllForRun(ctx, key); err != nil {
		return fmt.Errorf("cannot close the asks of run %s: %w", key, err)
	}
	issue, ended, err := f.endLocked(ctx, run)
	if err != nil || !ended {
		return err
	}
	closeRunSessions(ctx, f.d.Sessions, run)
	clearWorking(ctx, f.d.Slack, run)
	if err := f.d.Slack.React(ctx, run.ChannelID, run.RequestTS, slackpost.ReactionDone); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot add the done reaction of run %s", key)
	}
	if run.CardTS != "" {
		card := slackpost.Card{IssueKey: string(key), Title: issue.Title, URL: issue.URL, State: doneCardState}
		if err := f.d.Slack.UpdateCard(ctx, run.ChannelID, run.CardTS, card); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot update the card of run %s", key)
		}
	}
	log.Info().Ctx(ctx).Msgf("finished run %s without a PR", key)
	return nil
}

// endLocked does every write of the finish under the run lock. It reports false when the run had ended already.
func (f *Finisher) endLocked(ctx context.Context, run domain.Run) (linear.Issue, bool, error) {
	defer f.d.Guard.LockRun(run.IssueKey)()
	current, err := f.d.Runs.FindByKey(ctx, run.IssueKey)
	if err != nil {
		return linear.Issue{}, false, fmt.Errorf("cannot find run %s: %w", run.IssueKey, err)
	}
	if !current.EndedAt.IsZero() {
		return linear.Issue{}, false, nil
	}
	issue, err := f.d.Linear.IssueByKey(ctx, string(run.IssueKey))
	if err != nil {
		return linear.Issue{}, false, fmt.Errorf("cannot read issue %s: %w", run.IssueKey, err)
	}
	if err := (linearMirror{linear: f.d.Linear, registry: f.d.Registry}).setDone(ctx, run); err != nil {
		return linear.Issue{}, false, err
	}
	line := fmt.Sprintf("✅ %s done.", run.IssueKey)
	if err := f.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, line); err != nil {
		return linear.Issue{}, false, fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	broadcast(ctx, f.d.Channels, run.Product, line)
	if err := f.d.Runs.SetLastPostAt(ctx, run.IssueKey, f.d.Now()); err != nil {
		return linear.Issue{}, false, fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
	}
	if err := f.d.Runs.SetPhase(ctx, run.IssueKey, donePhase, f.d.Now()); err != nil {
		return linear.Issue{}, false, fmt.Errorf("cannot set phase of run %s: %w", run.IssueKey, err)
	}
	if err := f.d.Runs.End(ctx, run.IssueKey, f.d.Now()); err != nil {
		return linear.Issue{}, false, fmt.Errorf("cannot end run %s: %w", run.IssueKey, err)
	}
	return issue, true, nil
}
