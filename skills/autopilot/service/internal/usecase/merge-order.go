package usecase

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
)

// IOpenPRRuns reads the registered PRs of the active runs.
type IOpenPRRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
}

// openPR is the open registered PR of an active run.
type openPR struct {
	run  domain.Run
	repo domain.RunRepo
	ref  gh.PRRef
}

// openPRs lists the open registered PRs of the active runs other than skip in the GitHub repo owner/name, the lowest
// PR number first. An empty owner matches every owner.
func openPRs(ctx context.Context, runs IOpenPRRuns, skip domain.IssueKey, owner, name string) ([]openPR, error) {
	active, err := runs.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot list the active runs: %w", err)
	}
	var prs []openPR
	for _, run := range active {
		if run.IssueKey == skip {
			continue
		}
		repos, err := runs.Repos(ctx, run.IssueKey)
		if err != nil {
			return nil, fmt.Errorf("cannot read the repos of run %s: %w", run.IssueKey, err)
		}
		for _, repo := range repos {
			if repo.PRURL == "" || repo.Watch.State != prOpen {
				continue
			}
			ref, err := gh.ParsePRURL(repo.PRURL)
			if err != nil || !strings.EqualFold(ref.Repo, name) || (owner != "" && !strings.EqualFold(ref.Owner, owner)) {
				continue
			}
			prs = append(prs, openPR{run: run, repo: repo, ref: ref})
		}
	}
	slices.SortFunc(prs, func(a, b openPR) int { return a.ref.Number - b.ref.Number })
	return prs, nil
}

// IMergeOrderRuns is the part of the run store that the merge order uses.
type IMergeOrderRuns interface {
	IOpenPRRuns
	SetMergeAfter(ctx context.Context, key domain.IssueKey, repo, parent string, now time.Time) error
	SetLastPostAt(ctx context.Context, key domain.IssueKey, at time.Time) error
}

// mergeOrder holds back the merge of a PR while a lower PR of the same GitHub repo is open: PRs merge from the lower
// number to the higher one, and a stacked PR merges after its parent.
type mergeOrder struct {
	runs  IMergeOrderRuns
	slack IStatusSlack
	cards prCards
	now   func() time.Time
}

// hold reports whether the PR of repo must wait for a lower PR: the lowest open registered PR of another active run
// in the same GitHub repo with a lower number, else its stack parent while it is stacked. A held PR shows the wait on
// its card, and its thread hears once per parent which PR merges first. A merge click forces the redraw of its card.
func (o mergeOrder) hold(ctx context.Context, run domain.Run, repo domain.RunRepo, redraw bool) (bool, error) {
	ref, err := gh.ParsePRURL(repo.PRURL)
	if err != nil {
		return false, fmt.Errorf("cannot check the merge order of %s in run %s: %w", repo.Repo, run.IssueKey, err)
	}
	stored, err := o.runs.Repos(ctx, run.IssueKey)
	if err != nil {
		return false, fmt.Errorf("cannot read the repos of run %s: %w", run.IssueKey, err)
	}
	i := slices.IndexFunc(stored, func(r domain.RunRepo) bool { return r.Repo == repo.Repo })
	if i < 0 {
		return false, fmt.Errorf("repo %s of run %s has no PR record", repo.Repo, run.IssueKey)
	}
	prs, err := openPRs(ctx, o.runs, run.IssueKey, ref.Owner, ref.Repo)
	if err != nil {
		return false, err
	}
	parent := stored[i].Stack
	if len(prs) > 0 && prs[0].ref.Number < ref.Number {
		parent = domain.StackParent{IssueKey: prs[0].run.IssueKey, PRURL: prs[0].ref.URL()}
	}
	if parent.Branch == "" && parent.PRURL == "" {
		return false, nil
	}
	told := stored[i].MergeAfter == parent.ID()
	if redraw || !told {
		o.cards.redraw(ctx, run, repo, fmt.Sprintf("Merging after %s merges…", parent.Name()), "")
	}
	if told {
		return true, nil
	}
	line := fmt.Sprintf("Merge %s before %s: %s waits for it.", parent.Label(), run.IssueKey, run.IssueKey)
	if err := o.slack.Thread(ctx, run.ChannelID, run.ThreadTS, line); err != nil {
		return true, fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	if err := o.runs.SetMergeAfter(ctx, run.IssueKey, repo.Repo, parent.ID(), o.now()); err != nil {
		return true, err
	}
	if err := o.runs.SetLastPostAt(ctx, run.IssueKey, o.now()); err != nil {
		return true, fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
	}
	return true, nil
}

// IBatchGit reads the PR above a merge and its inline review comments.
type IBatchGit interface {
	View(ctx context.Context, prURL string) (gh.PullRequest, error)
	ReviewComments(ctx context.Context, ref gh.PRRef) ([]gh.ReviewComment, error)
}

// mergeBatch decides whether a merge is one of a batch of ready PRs of one GitHub repo: every merge of a batch but
// the last skips the post-merge build, so the build runs once, after the last merge.
type mergeBatch struct {
	registry config.Registry
	runs     IOpenPRRuns
	gh       IBatchGit
	verdicts IPROpenVerdicts
	reviews  IReviewApproval
}

// above finds the open registered PR of another active run right above the PR ref in its GitHub repo.
func (b mergeBatch) above(ctx context.Context, run domain.Run, ref gh.PRRef) (openPR, bool, error) {
	prs, err := openPRs(ctx, b.runs, run.IssueKey, ref.Owner, ref.Repo)
	if err != nil {
		return openPR{}, false, err
	}
	i := slices.IndexFunc(prs, func(p openPR) bool { return p.ref.Number > ref.Number })
	if i < 0 {
		return openPR{}, false, nil
	}
	return prs[i], true, nil
}

// joins reports whether next merges right after the PR ref, so the merge of ref may skip its build. next must pass
// what the PR watch checks before a wanted merge: its run is in the PR phase, it waits with a merge wish, merges
// cleanly with every check passed, has no new review feedback and passed the gate at its current head, which its wish
// pins when it is an auto merge. It is stacked on nothing or on ref, and needs no document approval.
func (b mergeBatch) joins(ctx context.Context, next openPR, ref gh.PRRef) (bool, error) {
	if next.run.Phase != prPhase || !next.repo.MergeWanted || (next.repo.Stack.ID() != "" && next.repo.Stack.PRURL != ref.URL()) || b.verdicts == nil {
		return false, nil
	}
	if b.reviews != nil && b.reviews.Enabled(next.run, next.repo.Repo) {
		return false, nil
	}
	pr, err := b.gh.View(ctx, next.ref.URL())
	if err != nil {
		return false, fmt.Errorf("cannot read the PR %s above %s: %w", next.ref.URL(), ref.URL(), err)
	}
	if strings.ToLower(pr.State) != prOpen || pr.HeadRefOID == "" || !pr.ReadyToMerge() {
		return false, nil
	}
	inline, err := b.gh.ReviewComments(ctx, next.ref)
	if err != nil {
		return false, fmt.Errorf("cannot read the review comments of %s: %w", next.ref.URL(), err)
	}
	seen, _ := time.Parse(time.RFC3339, next.repo.Watch.LastCommentID)
	if newReviewFeedback(pr, inline, seen) {
		return false, nil
	}
	if next.repo.MergeWantedSHA != "" {
		project, err := runProject(b.registry, next.run)
		if err != nil {
			return false, err
		}
		if !(project.AutoMerge || next.repo.MergeWantedByOwner) || next.repo.MergeWantedSHA != pr.HeadRefOID {
			return false, nil
		}
	}
	verdict, err := b.verdicts.Latest(ctx, next.run.IssueKey, next.repo.Repo)
	if err != nil {
		return false, fmt.Errorf("cannot read the gate of %s in run %s: %w", next.repo.Repo, next.run.IssueKey, err)
	}
	return verdict.SHA == pr.HeadRefOID && verdict.Passed(), nil
}

// plan tells how the merge of ref with the gh method flag fits a batch: skip when the PR above it joins the batch, so
// this merge skips its build; open when a PR of another run is open above it. A read error counts as no batch, so
// the merge builds as it does alone.
func (b mergeBatch) plan(ctx context.Context, run domain.Run, ref gh.PRRef, method string) (skip, open bool) {
	if !hasMergeCommit(method) {
		return false, false
	}
	next, found, err := b.above(ctx, run, ref)
	if err == nil && found {
		skip, err = b.joins(ctx, next, ref)
	}
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("merging %s of run %s outside a batch", ref.URL(), run.IssueKey)
		return false, false
	}
	return skip, found
}

// hasMergeCommit reports whether a merge with the gh method flag makes a merge commit, which can carry the skip-build
// marker; a rebase merge makes none.
func hasMergeCommit(method string) bool {
	return method == "--merge" || method == "--squash"
}
