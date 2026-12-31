package usecase

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	prOpen                 = "open"
	prMerged               = "merged"
	prClosed               = "closed"
	reviewChangesRequested = "CHANGES_REQUESTED"
	reviewCommented        = "COMMENTED"
)

// IPRWatchRuns is the part of the run store that the PR watch uses.
type IPRWatchRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
	SetPRWatch(ctx context.Context, key domain.IssueKey, repo string, w domain.PRWatch, now time.Time) error
	SetMerge(ctx context.Context, key domain.IssueKey, repo string, m domain.Merge, now time.Time) error
	SetMergeWanted(ctx context.Context, key domain.IssueKey, repo string, wanted bool, now time.Time) error
	SetMergeAfter(ctx context.Context, key domain.IssueKey, repo, parent string, now time.Time) error
	SetStack(ctx context.Context, key domain.IssueKey, repo string, parent domain.StackParent, now time.Time) error
	SetBuildSkipped(ctx context.Context, key domain.IssueKey, repo string, now time.Time) error
	SetPhase(ctx context.Context, key domain.IssueKey, phase domain.Phase, now time.Time) error
	SetLastPostAt(ctx context.Context, key domain.IssueKey, at time.Time) error
	End(ctx context.Context, key domain.IssueKey, now time.Time) error
}

// IReactSlack sets and clears the reactions on the request message of a run.
type IReactSlack interface {
	React(ctx context.Context, channelID, ts, name string) error
	Unreact(ctx context.Context, channelID, ts, name string) error
}

// IPRWatchSlack is the part of the Slack poster that the PR watch uses.
type IPRWatchSlack interface {
	IStatusSlack
	IReactSlack
	IPRCardSlack
}

// IPRGit reads pull requests, merges a wanted one, moves the PRs stacked on a merged one to the default branch and
// deletes the branch of a merged one.
type IPRGit interface {
	View(ctx context.Context, prURL string) (gh.PullRequest, error)
	ReviewComments(ctx context.Context, ref gh.PRRef) ([]gh.ReviewComment, error)
	MergeMethod(ctx context.Context, ref gh.PRRef) (string, error)
	Merge(ctx context.Context, d gh.MergeData) error
	SetBase(ctx context.Context, ref gh.PRRef, branch string) error
	DeleteBranch(ctx context.Context, ref gh.PRRef, branch string) error
}

// IPRSessions is the part of the agterm client that the PR watch uses.
type IPRSessions interface {
	Close(ctx context.Context, sessionID string) error
}

// IPRTests closes the test that the device runs for a run, also one that still starts.
type IPRTests interface {
	CloseFor(ctx context.Context, run domain.Run, repo string) (bool, error)
}

// IPRAsks closes the asks of a run that ends.
type IPRAsks interface {
	CloseAllForRun(ctx context.Context, key domain.IssueKey) error
}

type PRWatchData struct {
	// Channels copies the general run events to the project's other channels; nil means Slack only.
	Channels IBroadcast
	Registry config.Registry
	// Interval is the pause between two polls of the open PRs.
	Interval time.Duration
	Linear   IMirrorLinear
	// OwnerID is mentioned on the PR card, as when it was posted.
	OwnerID  string
	Slack    IPRWatchSlack
	Runs     IPRWatchRuns
	// Verdicts confirms the gate PASS of the head a wanted merge merges; nil merges no wish.
	Verdicts IVerdictHistory
	Asks     IPRAsks
	Sessions IPRSessions
	Waker    IRunWaker
	GH       IPRGit
	// Worktrees and RepoPath remove the worktree and the local branch of a merged repo.
	Worktrees IWorktrees
	RepoPath  func(repo string) string
	Guard     IRunGuard
	// Tests, when set, closes the test of a PR that was merged or closed.
	Tests IPRTests
	Reviews IReviewApproval
	PostDeploy *PostDeploy
	Cards *CardReconciliation
	Now   func() time.Time
	// Sleep pauses between two polls; it returns the context's error when the context ends.
	Sleep func(ctx context.Context, d time.Duration) error
}

// PRWatch polls the PR of every active run. New feedback, or a conflict with the base branch, becomes one pointer
// line typed into the idle run session; a PR whose merge the owner wants is merged once it is clean; a merged or
// closed PR ends the run. It is the one finish path of a merge, from Slack or from GitHub.
type PRWatch struct {
	d PRWatchData
}

func NewPRWatch(d PRWatchData) *PRWatch {
	return &PRWatch{d: d}
}

// Run polls every interval until the context ends; it returns the context's error then.
func (w *PRWatch) Run(ctx context.Context) error {
	for {
		if err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("PR watch failed")
		}
		if err := w.d.Sleep(ctx, w.d.Interval); err != nil {
			return err
		}
	}
}

// Tick polls the PRs of every active run once. A failing run does not stop the others.
func (w *PRWatch) Tick(ctx context.Context) error {
	runs, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list runs: %w", err)
	}
	var firstErr error
	for _, run := range runs {
		if err := w.watchRun(ctx, run); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("PR watch of run %s failed", run.IssueKey)
			if firstErr == nil {
				firstErr = err
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if w.d.Cards != nil {
		if err := w.d.Cards.Tick(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (w *PRWatch) watchRun(ctx context.Context, run domain.Run) error {
	repos, err := w.d.Runs.Repos(ctx, run.IssueKey)
	if err != nil {
		return fmt.Errorf("cannot read the repos of run %s: %w", run.IssueKey, err)
	}
	watched, stillOpen, merged := 0, false, false
	for _, repo := range repos {
		if repo.PRURL == "" {
			continue
		}
		watched++
		state := repo.Watch.State
		if state != prMerged && state != prClosed {
			if state, err = w.pollPR(ctx, run, repo); err != nil {
				return err
			}
		}
		stillOpen = stillOpen || (state != prMerged && state != prClosed)
		merged = merged || state == prMerged
	}
	if watched == 0 || stillOpen {
		return nil
	}
	return w.end(ctx, run, merged)
}

// pollPR reads one PR and returns its state. A merge or close is stored once, and a close is noted in the thread;
// a merge stores the PR's branch and merge commit too, and a pending deploy when the repo names a deploy job.
// The done line of the run tells the thread about a merge.
func (w *PRWatch) pollPR(ctx context.Context, run domain.Run, repo domain.RunRepo) (string, error) {
	ref, err := gh.ParsePRURL(repo.PRURL)
	if err != nil {
		return "", fmt.Errorf("cannot watch the PR of %s in run %s: %w", repo.Repo, run.IssueKey, err)
	}
	repo.PRURL = ref.URL()
	pr, err := w.d.GH.View(ctx, repo.PRURL)
	if err != nil {
		return "", fmt.Errorf("cannot read the PR of %s in run %s: %w", repo.Repo, run.IssueKey, err)
	}
	state := strings.ToLower(pr.State)
	if state != prMerged && state != prClosed {
		return prOpen, w.followUp(ctx, run, repo, ref, pr)
	}
	if state == prClosed {
		note := fmt.Sprintf("🚫 PR closed without a merge: %s", repo.PRURL)
		if err := w.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, note); err != nil {
			return "", fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
		}
		broadcast(ctx, w.d.Channels, run.Product, note)
		if err := w.d.Runs.SetLastPostAt(ctx, run.IssueKey, w.d.Now()); err != nil {
			return "", fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
		}
	}
	if state == prMerged {
		project, err := runProject(w.d.Registry, run)
		if err != nil {
			return "", err
		}
		merge := domain.Merge{Branch: pr.HeadRefName, SHA: pr.MergeCommit.OID, At: w.d.Now(), BuildSkipped: repo.Merge.BuildSkipped}
		if r, ok := project.Repo(repo.Repo); ok && r.Deploy.Manual == "" {
			merge.DeployState = domain.DeployPending
		}
		if err := w.d.Runs.SetMerge(ctx, run.IssueKey, repo.Repo, merge, w.d.Now()); err != nil {
			return "", fmt.Errorf("cannot store the merge of %s in run %s: %w", repo.Repo, run.IssueKey, err)
		}
		if err := w.retarget(ctx, run, ref, pr.HeadRefName); err != nil {
			return "", err
		}
	}
	watch := domain.PRWatch{State: state, LastCommentID: repo.Watch.LastCommentID, ConflictSHA: repo.Watch.ConflictSHA, CheckedAt: w.d.Now()}
	if err := w.d.Runs.SetPRWatch(ctx, run.IssueKey, repo.Repo, watch, w.d.Now()); err != nil {
		return "", fmt.Errorf("cannot store the PR state of %s in run %s: %w", repo.Repo, run.IssueKey, err)
	}
	if w.d.Tests != nil {
		// before the card: closing a test draws the card with its buttons
		if _, err := w.d.Tests.CloseFor(ctx, run, repo.Repo); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot close the test of %s in run %s", repo.Repo, run.IssueKey)
			line := slackpost.Escape(fmt.Sprintf("Could not close the test of %s: %s", repo.Repo, err))
			if err := w.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, line); err != nil {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot post to the thread of run %s", run.IssueKey)
			}
		}
	}
	cardState := prCardMerged
	if state == prClosed {
		cardState = prCardClosed
	}
	prCards{slack: w.d.Slack, ownerID: w.d.OwnerID}.redraw(ctx, run, repo, cardState, "")
	return state, nil
}

// followUp sends the pointer line when the PR has feedback newer than the last one pointed at, or conflicts with its
// base branch at a head commit not pointed at yet. A PR whose merge is wanted is merged once it merges cleanly and its
// checks passed; new reviews or comments drop the wish, and the wish of an auto merge or a pinned owner's wish counts
// for its head commit only (a Merge click also for a gated catch-up merge of it); a newer head drops the owner's
// pinned wish. Both wait for the next poll while the run reworks the PR. The status of the session does not
// count: the inbox waiter of a run keeps it active, and the pointer goes to the inbox.
func (w *PRWatch) followUp(ctx context.Context, run domain.Run, repo domain.RunRepo, ref gh.PRRef, pr gh.PullRequest) error {
	inline, err := w.d.GH.ReviewComments(ctx, ref)
	if err != nil {
		return fmt.Errorf("cannot read the review comments of %s in run %s: %w", repo.Repo, run.IssueKey, err)
	}
	seen, _ := time.Parse(time.RFC3339, repo.Watch.LastCommentID)
	newest := newestFeedback(pr, inline, seen)
	conflict := pr.Conflicting() && pr.HeadRefOID != repo.Watch.ConflictSHA
	feedback := newReviewFeedback(pr, inline, seen)
	merge := repo.MergeWanted && pr.ReadyToMerge() && !feedback && w.gatePassedAt(ctx, run.IssueKey, repo.Repo, pr.HeadRefOID)
	if merge && repo.MergeWantedSHA != "" {
		project, err := runProject(w.d.Registry, run)
		if err != nil {
			return err
		}
		merge = (project.AutoMerge || repo.MergeWantedByOwner) && w.pinnedHead(ctx, run, repo, pr.HeadRefOID) == headAuthorized
	}
	if repo.MergeWanted && repo.MergeWantedByOwner && pr.HeadRefOID != "" && run.Phase == prPhase && w.pinnedHead(ctx, run, repo, pr.HeadRefOID) == headRefused {
		if err := w.dropWish(ctx, run, repo, fmt.Sprintf("did not merge %s: its head changed after the merge was authorized; click Merge again", repo.PRURL)); err != nil {
			return err
		}
		repo.MergeWanted = false
	}
	if merge && run.Phase == prPhase {
		cards := prCards{slack: w.d.Slack, ownerID: w.d.OwnerID, runs: w.d.Runs, gh: w.d.GH}
		held, err := mergeOrder{runs: w.d.Runs, slack: w.d.Slack, cards: cards, now: w.d.Now}.hold(ctx, run, repo, false)
		if err != nil {
			return err
		}
		merge = !held
	}
	watch := domain.PRWatch{State: prOpen, LastCommentID: repo.Watch.LastCommentID, ConflictSHA: repo.Watch.ConflictSHA, CheckedAt: w.d.Now()}
	if !newest.IsZero() || conflict || merge {
		if run.Phase != prPhase {
			return nil
		}
		if merge {
			repo.MergeWantedSHA = pr.HeadRefOID
			return w.mergeWanted(ctx, run, repo, ref)
		}
		if repo.MergeWanted && feedback {
			if err := w.dropWish(ctx, run, repo, fmt.Sprintf("did not merge %s: it has new review feedback", repo.PRURL)); err != nil {
				return err
			}
		}
		line := fmt.Sprintf("PR feedback on %s: run the follow-up loop; %s", repo.PRURL, strings.Join(feedbackCauses(pr, inline, seen, conflict), "; "))
		if err := w.d.Waker.Deliver(ctx, run.IssueKey, line); err != nil {
			return fmt.Errorf("cannot send the PR feedback pointer to run %s: %w", run.IssueKey, err)
		}
		if !newest.IsZero() {
			watch.LastCommentID = newest.UTC().Format(time.RFC3339)
		}
		if conflict {
			watch.ConflictSHA = pr.HeadRefOID
		}
	}
	if err := w.d.Runs.SetPRWatch(ctx, run.IssueKey, repo.Repo, watch, w.d.Now()); err != nil {
		return fmt.Errorf("cannot store the PR watch of %s in run %s: %w", repo.Repo, run.IssueKey, err)
	}
	return nil
}

// gatePassedAt reports whether the latest gate of repo passed at sha: a wanted merge merges only a gated head.
func (w *PRWatch) gatePassedAt(ctx context.Context, key domain.IssueKey, repo, sha string) bool {
	if w.d.Verdicts == nil {
		return false
	}
	verdict, err := w.d.Verdicts.Latest(ctx, key, repo)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the gate of %s in run %s before its pinned merge", repo, key)
		return false
	}
	return verdict.SHA == sha && verdict.Passed()
}

// headAuth says whether a pinned merge wish covers a head.
type headAuth int

const (
	// headRefused is a head the wish does not cover: the wish drops.
	headRefused headAuth = iota
	// headAuthorized is the pinned head, or for a Merge click a catch-up merge of it that passed the light merge gate.
	headAuthorized
	// headPending is a new head of a Merge click with no gate verdict yet: the wish waits for its gate.
	headPending
)

// pinnedHead says whether the pinned wish of repo covers head: the pinned head always, and for a Merge click also a
// chain of catch-up merges back to the pinned head whose light merge gates passed.
func (w *PRWatch) pinnedHead(ctx context.Context, run domain.Run, repo domain.RunRepo, head string) headAuth {
	if head == repo.MergeWantedSHA {
		return headAuthorized
	}
	if !repo.MergeWantedCatchUp || w.d.Verdicts == nil {
		return headRefused
	}
	verdict, err := w.d.Verdicts.FindBySHA(ctx, run.IssueKey, repo.Repo, head)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the gate of %s in run %s at %s", repo.Repo, run.IssueKey, domain.ShortSHA(head))
		}
		return headPending
	}
	for range maxCatchUpMerges {
		if !verdict.Passed() || verdict.MergeParent == "" {
			return headRefused
		}
		if verdict.MergeParent == repo.MergeWantedSHA {
			return headAuthorized
		}
		if verdict, err = w.d.Verdicts.FindBySHA(ctx, run.IssueKey, repo.Repo, verdict.MergeParent); err != nil {
			return headRefused
		}
	}
	return headRefused
}

// mergeWanted merges the PR whose merge the owner wanted; the next poll sees the merge and finishes the run. The merge
// skips its build when the PR above it waits to merge right after it. A failed merge drops the wish, brings the
// card's buttons back and is told in the thread.
func (w *PRWatch) mergeWanted(ctx context.Context, run domain.Run, repo domain.RunRepo, ref gh.PRRef) error {
	if w.d.Reviews != nil && w.d.Reviews.Enabled(run, repo.Repo) {
		if err := w.d.Reviews.Require(ctx, run, repo, repo.MergeWantedSHA); err != nil {
			return fmt.Errorf("cannot merge without current document approval: %w", err)
		}
	}
	method, err := w.d.GH.MergeMethod(ctx, ref)
	skip := false
	if err == nil {
		batch := mergeBatch{registry: w.d.Registry, runs: w.d.Runs, gh: w.d.GH, verdicts: w.d.Verdicts, reviews: w.d.Reviews}
		skip, _ = batch.plan(ctx, run, ref, method)
		err = w.d.GH.Merge(ctx, gh.MergeData{URL: repo.PRURL, Method: method, HeadSHA: repo.MergeWantedSHA, SkipBuild: skip})
	}
	if err == nil {
		log.Info().Ctx(ctx).Msgf("merged %s of run %s as the owner wanted (build skipped for a batch: %t)", repo.PRURL, run.IssueKey, skip)
		if !skip {
			return nil
		}
		if err := w.d.Runs.SetBuildSkipped(ctx, run.IssueKey, repo.Repo, w.d.Now()); err != nil {
			return fmt.Errorf("cannot store the skipped build of %s in run %s: %w", repo.Repo, run.IssueKey, err)
		}
		return nil
	}
	log.Warn().Ctx(ctx).Err(err).Msgf("cannot merge %s of run %s", repo.PRURL, run.IssueKey)
	return w.dropWish(ctx, run, repo, fmt.Sprintf("could not merge %s: %s", repo.PRURL, err))
}

// retarget moves every open registered PR whose base is head, the branch of a merged PR, to its default branch before
// the branch is deleted, and forgets its stack parent. The conflict pointer then drives its catch-up merge if one is
// needed.
func (w *PRWatch) retarget(ctx context.Context, run domain.Run, merged gh.PRRef, head string) error {
	if head == "" {
		return nil
	}
	children, err := openPRs(ctx, w.d.Runs, run.IssueKey, merged.Owner, merged.Repo)
	if err != nil {
		return err
	}
	for _, child := range children {
		pr, err := w.d.GH.View(ctx, child.ref.URL())
		if err != nil {
			return fmt.Errorf("cannot read the PR %s stacked on %s: %w", child.ref.URL(), merged.URL(), err)
		}
		if pr.BaseRefName != head && child.repo.Stack.Branch != head {
			continue
		}
		project, err := runProject(w.d.Registry, child.run)
		if err != nil {
			return err
		}
		configured, ok := project.Repo(child.repo.Repo)
		if !ok {
			return fmt.Errorf("repo %s of run %s is not in the registry", child.repo.Repo, child.run.IssueKey)
		}
		if pr.BaseRefName == head {
			if err := w.d.GH.SetBase(ctx, child.ref, configured.DefaultBranch); err != nil {
				return fmt.Errorf("cannot move %s from %s to %s: %w", child.ref.URL(), head, configured.DefaultBranch, err)
			}
			log.Info().Ctx(ctx).Msgf("moved %s of run %s from %s to %s after %s of run %s merged",
				child.ref.URL(), child.run.IssueKey, head, configured.DefaultBranch, merged.URL(), run.IssueKey)
		}
		if err := w.d.Runs.SetStack(ctx, child.run.IssueKey, child.repo.Repo, domain.StackParent{}, w.d.Now()); err != nil {
			return err
		}
	}
	return nil
}

// dropWish forgets that the merge of a PR is wanted, brings the card's buttons back and tells the thread why.
func (w *PRWatch) dropWish(ctx context.Context, run domain.Run, repo domain.RunRepo, why string) error {
	if err := w.d.Runs.SetMergeWanted(ctx, run.IssueKey, repo.Repo, false, w.d.Now()); err != nil {
		return fmt.Errorf("cannot drop the merge wish of %s in run %s: %w", repo.Repo, run.IssueKey, err)
	}
	prCards{slack: w.d.Slack, ownerID: w.d.OwnerID, runs: w.d.Runs, gh: w.d.GH}.redraw(ctx, run, repo, "", "")
	if err := w.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, slackpost.Escape(why)); err != nil {
		return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	if err := w.d.Runs.SetLastPostAt(ctx, run.IssueKey, w.d.Now()); err != nil {
		return fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
	}
	return nil
}

// newestFeedback is the time of the newest review, comment or failed check after since; zero when there is none.
// feedbackCauses names what the pointer line is about, so the run knows where to look: a conflict with the base
// branch, the failed checks and the count of new reviews and comments since the last pointer.
func feedbackCauses(pr gh.PullRequest, inline []gh.ReviewComment, since time.Time, conflict bool) []string {
	var causes []string
	if conflict {
		causes = append(causes, fmt.Sprintf("conflict: the PR conflicts with %[1]s, merge origin/%[1]s and resolve; a catch-up merge needs only the light merge gate", pr.BaseRefName))
	}
	var failed []string
	for _, c := range pr.Checks {
		if c.Failed() && c.At().After(since) {
			failed = append(failed, c.Label())
		}
	}
	if len(failed) > 0 {
		causes = append(causes, fmt.Sprintf("failed checks: %s", strings.Join(failed, ", ")))
	}
	feedback := 0
	for _, r := range pr.Reviews {
		if (r.State == reviewChangesRequested || r.State == reviewCommented) && r.SubmittedAt.After(since) {
			feedback++
		}
	}
	for _, c := range pr.Comments {
		if c.CreatedAt.After(since) {
			feedback++
		}
	}
	for _, c := range inline {
		if c.CreatedAt.After(since) {
			feedback++
		}
	}
	if feedback > 0 {
		causes = append(causes, fmt.Sprintf("new reviews or comments: %d", feedback))
	}
	return causes
}

// newReviewFeedback reports whether the PR has a review or comment after since; a failed check does not count. A
// wanted merge waits while it has one.
func newReviewFeedback(pr gh.PullRequest, inline []gh.ReviewComment, since time.Time) bool {
	pr.Checks = nil
	return !newestFeedback(pr, inline, since).IsZero()
}

func newestFeedback(pr gh.PullRequest, inline []gh.ReviewComment, since time.Time) time.Time {
	var newest time.Time
	note := func(t time.Time) {
		if t.After(since) && t.After(newest) {
			newest = t
		}
	}
	for _, r := range pr.Reviews {
		if r.State == reviewChangesRequested || r.State == reviewCommented {
			note(r.SubmittedAt)
		}
	}
	for _, c := range pr.Comments {
		note(c.CreatedAt)
	}
	for _, c := range inline {
		note(c.CreatedAt)
	}
	for _, c := range pr.Checks {
		if c.Failed() {
			note(c.At())
		}
	}
	return newest
}

// end finishes a run whose PRs are all merged or closed. A merge whose repos a person deploys moves Linear to done
// unless it is done already; a merge with a pending deploy leaves Linear, the phase and the working reaction to the
// deploy watch. The Linear write and the end of the run happen under the run lock, after a recheck, so a cancel
// cannot flip the status in between. Every step can run again after a failure: the run ends last.
func (w *PRWatch) end(ctx context.Context, run domain.Run, merged bool) error {
	// CloseAllForRun takes the run lock itself, so the lock below starts after it
	if err := w.d.Asks.CloseAllForRun(ctx, run.IssueKey); err != nil {
		return fmt.Errorf("cannot close the asks of run %s: %w", run.IssueKey, err)
	}
	repos, err := w.d.Runs.Repos(ctx, run.IssueKey)
	if err != nil {
		return fmt.Errorf("cannot read the repos of run %s: %w", run.IssueKey, err)
	}
	deploying := false
	for _, repo := range repos {
		deploying = deploying || repo.Merge.DeployState.Watched()
	}
	if merged && w.d.PostDeploy != nil {
		for _, repo := range repos {
			if repo.Watch.State != prMerged || !repo.Merge.DeployState.Watched() { continue }
			if _, err := w.d.PostDeploy.Plan(run, repo); err != nil { return fmt.Errorf("cannot preserve post-deploy work before run closure: %w", err) }
		}
	}
	ended, err := w.endLocked(ctx, run, merged && !deploying)
	if err != nil || !ended {
		return err
	}
	closeRunSessions(ctx, w.d.Sessions, run)
	switch {
	case !merged:
		clearWorking(ctx, w.d.Slack, run)
	case deploying:
		w.removeBranches(ctx, run, repos)
	default:
		w.removeBranches(ctx, run, repos)
		w.finishByHand(ctx, run, repos)
	}
	return nil
}

// finishByHand tells the thread and the request that the run is done and how a person deploys it. The run has
// ended, so a failure is only logged.
func (w *PRWatch) finishByHand(ctx context.Context, run domain.Run, repos []domain.RunRepo) {
	line := fmt.Sprintf("✅ %s done.", run.IssueKey)
	project, err := runProject(w.d.Registry, run)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read how run %s deploys", run.IssueKey)
	} else if manual := handDeploys(project, repos); manual != "" {
		line = fmt.Sprintf("✅ %s done. Deploy it by hand: %s.", run.IssueKey, manual)
	}
	if err := w.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, line); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot post the done line of run %s", run.IssueKey)
	} else {
		broadcast(ctx, w.d.Channels, run.Product, line)
	}
	clearWorking(ctx, w.d.Slack, run)
	if err := w.d.Slack.React(ctx, run.ChannelID, run.RequestTS, slackpost.ReactionDone); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot add the done reaction of run %s", run.IssueKey)
	}
}

// removeBranches removes the branch of every merged repo: the worktree, the local branch and the branch on GitHub.
// A closed PR keeps its branch. The run has ended, so every failure is only logged and the next repo still runs.
func (w *PRWatch) removeBranches(ctx context.Context, run domain.Run, repos []domain.RunRepo) {
	for _, repo := range repos {
		if repo.Watch.State != prMerged || repo.Merge.Branch == "" {
			continue
		}
		if run.WorktreeBase != "" {
			dir := filepath.Join(run.WorktreeBase, repo.Repo)
			if err := w.d.Worktrees.RemoveWorktree(ctx, w.d.RepoPath(repo.Repo), dir, repo.Merge.Branch, true); err != nil {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove the worktree of %s in run %s", repo.Repo, run.IssueKey)
			}
		}
		ref, err := gh.ParsePRURL(repo.PRURL)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot delete the branch of %s in run %s", repo.Repo, run.IssueKey)
			continue
		}
		if err := w.d.GH.DeleteBranch(ctx, ref, repo.Merge.Branch); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot delete branch %s of %s in run %s", repo.Merge.Branch, repo.Repo, run.IssueKey)
		}
	}
}

// endLocked reports false when the run had ended already, for example by a cancel: nothing is written then.
// done moves Linear and the phase to done.
func (w *PRWatch) endLocked(ctx context.Context, run domain.Run, done bool) (bool, error) {
	defer w.d.Guard.LockRun(run.IssueKey)()
	current, err := w.d.Runs.FindByKey(ctx, run.IssueKey)
	if err != nil {
		return false, fmt.Errorf("cannot find run %s: %w", run.IssueKey, err)
	}
	if !current.EndedAt.IsZero() {
		return false, nil
	}
	if done {
		if err := (linearMirror{linear: w.d.Linear, registry: w.d.Registry}).setDone(ctx, run); err != nil {
			return false, err
		}
		if current.Phase != donePhase {
			if err := w.d.Runs.SetPhase(ctx, run.IssueKey, donePhase, w.d.Now()); err != nil {
				return false, fmt.Errorf("cannot set phase of run %s: %w", run.IssueKey, err)
			}
		}
	}
	if err := w.d.Runs.End(ctx, run.IssueKey, w.d.Now()); err != nil {
		return false, fmt.Errorf("cannot end run %s: %w", run.IssueKey, err)
	}
	return true, nil
}

// clearWorking takes the working reaction off the request of a run that ended. The run has ended, so a failure is
// only logged.
func clearWorking(ctx context.Context, slack IReactSlack, run domain.Run) {
	if err := slack.Unreact(ctx, run.ChannelID, run.RequestTS, slackpost.ReactionWorking); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove the working reaction of run %s", run.IssueKey)
	}
}

// ISessionCloser closes agterm sessions.
type ISessionCloser interface {
	Close(ctx context.Context, sessionID string) error
}

// closeRunSessions closes the item rows of a run, then its session. The run has ended, so a failure is only logged.
func closeRunSessions(ctx context.Context, sessions ISessionCloser, run domain.Run) {
	items, err := engine.LoadItems(run.WorktreeBase)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the rows of run %s", run.IssueKey)
	}
	var ids []string
	for _, item := range items {
		ids = append(ids, item.RowID)
	}
	for _, id := range append(ids, run.SessionID) {
		if id == "" {
			continue
		}
		if err := sessions.Close(ctx, id); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot close session %s of run %s", id, run.IssueKey)
		}
	}
}
