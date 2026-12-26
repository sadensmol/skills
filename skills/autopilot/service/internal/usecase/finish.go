package usecase

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	doneCardState     = "done"
	planningPhase     = "planning"
	implementingPhase = "implementing"
	runPolicyFolder   = ".autopilot"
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
	Git      *git.Git
	Now      func() time.Time
}

// Finisher ends a run whose work changes no code, such as a story split into child issues: it has no PR whose merge
// would end it. The worktree stays.
// finishSlackTimeout bounds the Slack writes of a finish after the caller's request has ended.
const finishSlackTimeout = time.Minute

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
	if run.Phase != planningPhase && run.Phase != implementingPhase && run.Phase != qaPhase {
		return fmt.Errorf("run %s is in phase %s: only a run that changes no code finishes without a PR, in phase %s, %s or %s",
			key, run.Phase, planningPhase, implementingPhase, qaPhase)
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
	if run.Phase != planningPhase {
		if err := f.verifyNoCodeChange(ctx, run, repos); err != nil {
			return err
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
	// the caller usually runs in the run session, so closing it ends the caller's request; the Slack writes below
	// must outlive it
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishSlackTimeout)
	defer cancel()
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

// verifyNoCodeChange refuses a run past planning unless every repo checkout of the run has no commit ahead of its
// default branch and no uncommitted change outside the run's policy folder. A repo the run recorded must have a
// checkout, and at least one checkout must be verified.
func (f *Finisher) verifyNoCodeChange(ctx context.Context, run domain.Run, repos []domain.RunRepo) error {
	project, err := runProject(f.d.Registry, run)
	if err != nil {
		return err
	}
	for _, r := range repos {
		if _, ok := project.Repo(r.Repo); !ok {
			return fmt.Errorf("run %s cannot finish: repo %s is not in the registry, so its changes cannot be verified", run.IssueKey, r.Repo)
		}
	}
	if run.WorktreeBase == "" {
		return fmt.Errorf("run %s cannot finish in phase %s: it has no worktree to verify that it changes no code", run.IssueKey, run.Phase)
	}
	verified := 0
	for _, repo := range project.Repos {
		checkout := filepath.Join(run.WorktreeBase, repo.Name)
		recorded := slices.ContainsFunc(repos, func(r domain.RunRepo) bool { return r.Repo == repo.Name })
		if _, err := os.Stat(checkout); errors.Is(err, fs.ErrNotExist) && !recorded {
			continue
		}
		state, err := f.d.Git.BaseState(ctx, checkout, repo.DefaultBranch)
		if err != nil {
			return fmt.Errorf("run %s cannot finish: cannot verify the commits of repo %s: %w", run.IssueKey, repo.Name, err)
		}
		if state.Ahead {
			return fmt.Errorf("run %s cannot finish: repo %s has commits ahead of origin/%s", run.IssueKey, repo.Name, repo.DefaultBranch)
		}
		changes, err := f.d.Git.ChangesOutside(ctx, checkout, runPolicyFolder)
		if err != nil {
			return fmt.Errorf("run %s cannot finish: cannot verify the uncommitted changes of repo %s: %w", run.IssueKey, repo.Name, err)
		}
		if changes != "" {
			return fmt.Errorf("run %s cannot finish: repo %s has uncommitted changes outside %s: %s", run.IssueKey, repo.Name, runPolicyFolder, changes)
		}
		verified++
	}
	if verified == 0 {
		return fmt.Errorf("run %s cannot finish in phase %s: it has no repo checkout to verify that it changes no code", run.IssueKey, run.Phase)
	}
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
