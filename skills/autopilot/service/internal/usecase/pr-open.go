package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

// IPROpenRuns is the part of the run store that a PR registration uses.
type IPROpenRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	ListActive(ctx context.Context) ([]domain.Run, error)
	SetStack(ctx context.Context, key domain.IssueKey, repo string, parent domain.StackParent, now time.Time) error
	SetPR(ctx context.Context, key domain.IssueKey, repo, prURL string, now time.Time) error
	SetPRWatch(ctx context.Context, key domain.IssueKey, repo string, w domain.PRWatch, now time.Time) error
	SetAutoMergeWanted(ctx context.Context, key domain.IssueKey, repo, sha string, now time.Time) error
	SetPRCard(ctx context.Context, key domain.IssueKey, repo string, card domain.PRCard, now time.Time) error
	SetLastPostAt(ctx context.Context, key domain.IssueKey, at time.Time) error
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
}

// IPRAutoMerge merges the ready PR of a project whose auto merge is on.
type IPRAutoMerge interface {
	MergeRepo(ctx context.Context, run domain.Run, repo domain.RunRepo) error
}

// IPROpenVerdicts reads the gate verdicts.
type IPROpenVerdicts interface {
	Latest(ctx context.Context, key domain.IssueKey, repo string) (domain.Verdict, error)
}

// IPROpenGit reads the creation time of a pull request.
type IPROpenGit interface {
	View(ctx context.Context, prURL string) (gh.PullRequest, error)
}

// IPROpenSlack is the part of the Slack poster that a PR registration uses.
type IPROpenSlack interface {
	IPRCardSlack
	IStatusSlack
	Mention(ctx context.Context, channelID, threadTS, userID, text string) error
	PRCard(ctx context.Context, channelID, threadTS string, c slackpost.PRCard) (string, error)
}

type PROpenData struct {
	// Channels copies the general run events to the project's other channels; nil means Slack only.
	Channels IBroadcast
	FixtureCheck func(context.Context, domain.IssueKey, string, string) error
	// Registry names the repos a PR may belong to.
	Registry config.Registry
	GH       IPROpenGit
	OwnerID  string
	Slack    IPROpenSlack
	Runs     IPROpenRuns
	Verdicts IPROpenVerdicts
	Guard    IRunGuard
	// TestPages gives the Test button of a repo that can be tried before the merge.
	TestPages TestPages
	// Tests, when set, closes the test of the version that a rework replaces.
	Tests IPRTests
	// Merger merges the PR at once when the project's auto merge is on; nil leaves every PR to the owner.
	Merger IPRAutoMerge
	Reviews *DocumentReviews
	Now    func() time.Time
}

// PROpen records the PR of a run and hands it to the owner with the manual checks of the latest verdict.
type PROpen struct {
	d PROpenData
}

func NewPROpen(d PROpenData) *PROpen {
	return &PROpen{d: d}
}

// Open stores the PR for watching and posts it to the thread with an @mention of the owner, its manual checks,
// a Review link and a Merge button. The URL must be a plain github.com pull request of a repo of the run's product; only its canonical
// form is stored. The watch counts feedback from the creation time of the PR on, so a check that failed before this call is not missed.
// The repo of the PR is the repo in its URL; it must be named like the product's repo in the registry.
func (p *PROpen) Open(ctx context.Context, key domain.IssueKey, rawURL string) error {
	ref, err := gh.ParsePRURL(rawURL)
	if err != nil {
		return err
	}
	prURL := ref.URL()
	defer p.d.Guard.LockRun(key)()
	run, err := p.activeRun(ctx, key)
	if err != nil {
		return err
	}
	project, err := runProject(p.d.Registry, run)
	if err != nil {
		return err
	}
	if !project.HasRepo(ref.Repo) {
		return fmt.Errorf("repo %s is not a repo of product %s", ref.Repo, run.Product)
	}
	if p.d.Reviews != nil {
		if err := p.d.Reviews.RequirePublication(ctx, run, ref.Repo); err != nil {
			return err
		}
	}
	pr, err := p.d.GH.View(ctx, prURL)
	if err != nil {
		return fmt.Errorf("cannot read the PR %s: %w", prURL, err)
	}
	if p.d.FixtureCheck != nil {
		if err := p.d.FixtureCheck(ctx, key, ref.Repo, pr.HeadRefOID); err != nil { return err }
	}
	if p.d.Reviews != nil {
		if configured, ok := project.Repo(ref.Repo); ok && configured.Review.Mode == "local" {
			if err := p.d.Reviews.Require(ctx, run, domain.RunRepo{Repo: ref.Repo, PRURL: prURL}, pr.HeadRefOID); err != nil {
				return err
			}
		}
	}
	now := p.d.Now()
	if err := p.d.Runs.SetPR(ctx, key, ref.Repo, prURL, now); err != nil {
		return err
	}
	watch := domain.PRWatch{State: prOpen, LastCommentID: pr.CreatedAt.UTC().Format(time.RFC3339), CheckedAt: now}
	if err := p.d.Runs.SetPRWatch(ctx, key, ref.Repo, watch, now); err != nil {
		return err
	}
	stack, err := p.stackParent(ctx, run, ref, pr.BaseRefName)
	if err != nil {
		return err
	}
	if err := p.d.Runs.SetStack(ctx, key, ref.Repo, stack, now); err != nil {
		return err
	}
	verdict, err := p.d.Verdicts.Latest(ctx, key, ref.Repo)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("cannot read the verdict of %s in run %s: %w", ref.Repo, key, err)
	}
	reviewPending := false
	if r, ok := project.Repo(ref.Repo); ok { reviewPending = r.Review.Enabled() }
	if p.d.Reviews != nil {
		reviewPending, err = p.d.Reviews.Prepare(ctx, run, domain.RunRepo{Repo: ref.Repo, PRURL: prURL}, pr.HeadRefOID)
		if err != nil { return fmt.Errorf("cannot prepare pre-merge document approval: %w", err) }
	}
	text := withStack(prOpenText(prURL, verdict), stack)
	if project.AutoMerge && p.d.Merger != nil {
		if reviewPending {
			return p.postCard(ctx, run, ref, text)
		}
		return p.autoMerge(ctx, run, ref, mergeNote{text: text, quiet: testsAlone(project, ref.Repo), headSHA: pr.HeadRefOID})
	}
	return p.postCard(ctx, run, ref, text)
}

// stackParent is the PR whose head branch base is: the open registered PR of another active run in the same GitHub
// repo, or only the branch when no run registered it. It is zero when base is the repo's default branch or unknown.
func (p *PROpen) stackParent(ctx context.Context, run domain.Run, ref gh.PRRef, base string) (domain.StackParent, error) {
	project, err := runProject(p.d.Registry, run)
	if err != nil {
		return domain.StackParent{}, err
	}
	configured, ok := project.Repo(ref.Repo)
	if !ok || base == "" || base == configured.DefaultBranch {
		return domain.StackParent{}, nil
	}
	prs, err := openPRs(ctx, p.d.Runs, run.IssueKey, ref.Owner, ref.Repo)
	if err != nil {
		return domain.StackParent{}, err
	}
	for _, parent := range prs {
		pr, err := p.d.GH.View(ctx, parent.ref.URL())
		if err != nil {
			return domain.StackParent{}, fmt.Errorf("cannot read the PR %s: %w", parent.ref.URL(), err)
		}
		if pr.HeadRefName == base {
			return domain.StackParent{IssueKey: parent.run.IssueKey, PRURL: parent.ref.URL(), Branch: base}, nil
		}
	}
	return domain.StackParent{Branch: base}, nil
}

// withStack adds to the text of a stacked PR's card which PR merges first.
func withStack(text string, stack domain.StackParent) string {
	if stack.Branch == "" {
		return text
	}
	return fmt.Sprintf("%s\nStacked on %s: merge %s first.", text, stack.Label(), stack.Name())
}

// mergeNote is the thread line of a PR that merges by itself; quiet when the test that follows is the owner's news.
type mergeNote struct {
	text  string
	quiet bool
	// headSHA is the only commit that may merge.
	headSHA string
}

// testsAlone reports whether a merged PR of repo reaches the owner as a started test, with no step of the owner.
func testsAlone(project config.Project, repoName string) bool {
	repo, ok := project.Repo(repoName)
	return ok && project.AutoMerge && project.AutoTest && repo.Test.Start != ""
}

// autoMerge tells the thread that the ready PR merges now and merges it, with no buttons and no question to the
// owner. A failed merge is told in the thread by the merge; the PR watch finishes the run after the merge.
func (p *PROpen) autoMerge(ctx context.Context, run domain.Run, ref gh.PRRef, note mergeNote) error {
	merged := domain.RunRepo{Repo: ref.Repo, PRURL: ref.URL(), MergeWantedSHA: note.headSHA}
	// the PR watch tries once more when this merge fails
	if err := p.d.Runs.SetAutoMergeWanted(ctx, run.IssueKey, ref.Repo, note.headSHA, p.d.Now()); err != nil {
		return fmt.Errorf("cannot store the merge wish of %s in run %s: %w", ref.Repo, run.IssueKey, err)
	}
	if note.quiet {
		return p.d.Merger.MergeRepo(ctx, run, merged)
	}
	if err := p.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, fmt.Sprintf("%s\n%s", note.text, autoMergeLine)); err != nil {
		return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	broadcast(ctx, p.d.Channels, run.Product, fmt.Sprintf("%s\n%s", note.text, autoMergeLine))
	if err := p.d.Runs.SetLastPostAt(ctx, run.IssueKey, p.d.Now()); err != nil {
		return fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
	}
	return p.d.Merger.MergeRepo(ctx, run, merged)
}

// autoMergeLine follows the ready line of a PR whose project merges by itself.
const autoMergeLine = "Auto merge is on: merging it now."

// postCard posts the PR card with its buttons to the thread and stores it.
func (p *PROpen) postCard(ctx context.Context, run domain.Run, ref gh.PRRef, text string) error {
	card := slackpost.PRCard{IssueKey: string(run.IssueKey), PRURL: ref.URL(), Repo: ref.Repo, UserID: p.d.OwnerID, Text: text,
		TestURL: p.d.TestPages.URL(run, ref.Repo)}
	ts, err := p.d.Slack.PRCard(ctx, run.ChannelID, run.ThreadTS, card)
	if err != nil {
		return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	broadcast(ctx, p.d.Channels, run.Product, text)
	// the card is posted: a second call would post it again, and without the stored card only its redraw is lost
	if err := p.d.Runs.SetPRCard(ctx, run.IssueKey, ref.Repo, domain.PRCard{TS: ts, Text: card.Text}, p.d.Now()); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot store the PR card of %s in run %s", ref.URL(), run.IssueKey)
	}
	if err := p.d.Runs.SetLastPostAt(ctx, run.IssueKey, p.d.Now()); err != nil {
		return fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
	}
	return nil
}

// Reworked tells the owner in the thread that the rework of a registered PR is pushed, with what changed and a new
// card: its Test button starts the new version. The test of the old version is closed and the old card loses its
// buttons. The watch of the PR stays as it is, so feedback that was pointed at once is not pointed at again.
func (p *PROpen) Reworked(ctx context.Context, key domain.IssueKey, rawURL, summary string) error {
	if strings.TrimSpace(summary) == "" {
		return errors.New("the rework needs a line that says what changed")
	}
	ref, err := gh.ParsePRURL(rawURL)
	if err != nil {
		return err
	}
	defer p.d.Guard.LockRun(key)()
	run, err := p.activeRun(ctx, key)
	if err != nil {
		return err
	}
	repos, err := p.d.Runs.Repos(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot read the repos of run %s: %w", key, err)
	}
	i := slices.IndexFunc(repos, func(r domain.RunRepo) bool { return r.PRURL == ref.URL() })
	if i < 0 {
		return fmt.Errorf("%s is not a PR of run %s: register it with autopilot pr first", ref.URL(), key)
	}
	if p.d.FixtureCheck != nil {
		pr, err := p.d.GH.View(ctx, ref.URL())
		if err != nil { return fmt.Errorf("cannot verify fixture rework head: %w", err) }
		if err := p.d.FixtureCheck(ctx, key, ref.Repo, pr.HeadRefOID); err != nil { return err }
	}
	if p.d.Reviews != nil {
		project, err := runProject(p.d.Registry, run)
		if err != nil {
			return err
		}
		if configured, ok := project.Repo(ref.Repo); ok && configured.Review.Mode == "local" {
			pr, err := p.d.GH.View(ctx, ref.URL())
			if err != nil {
				return fmt.Errorf("cannot read revised publication scope: %w", err)
			}
			if err := p.d.Reviews.Require(ctx, run, repos[i], pr.HeadRefOID); err != nil {
				return err
			}
		}
	}
	verdict, err := p.d.Verdicts.Latest(ctx, key, ref.Repo)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("cannot read the verdict of %s in run %s: %w", ref.Repo, key, err)
	}
	if p.d.Tests != nil {
		// the new version can be tested only when the old one is closed, but the owner must hear of it anyway
		if _, err := p.d.Tests.CloseFor(ctx, run, ref.Repo); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot close the old test of %s in run %s", ref.Repo, key)
			summary = fmt.Sprintf("%s\nCould not close the old test: %s", summary, err)
		}
	}
	text := withStack(reworkText(ref.URL(), summary, verdict), repos[i].Stack)
	if project, err := runProject(p.d.Registry, run); err == nil && project.AutoMerge && p.d.Merger != nil {
		pr, err := p.d.GH.View(ctx, ref.URL())
		if err != nil {
			return fmt.Errorf("cannot read the PR %s: %w", ref.URL(), err)
		}
		reviewPending := false
		if r, ok := project.Repo(ref.Repo); ok { reviewPending = r.Review.Enabled() }
		if p.d.Reviews != nil {
			reviewPending, err = p.d.Reviews.Prepare(ctx, run, repos[i], pr.HeadRefOID)
			if err != nil { return fmt.Errorf("cannot prepare revised document approval: %w", err) }
		}
		if reviewPending { return p.postCard(ctx, run, ref, text) }
		prCards{slack: p.d.Slack, ownerID: p.d.OwnerID}.redraw(ctx, run, repos[i], prCardReplaced, "")
		return p.autoMerge(ctx, run, ref, mergeNote{text: text, quiet: testsAlone(project, ref.Repo), headSHA: pr.HeadRefOID})
	}
	if p.d.Reviews != nil && p.d.Reviews.Enabled(run, ref.Repo) {
		pr, err := p.d.GH.View(ctx, ref.URL())
		if err != nil { return fmt.Errorf("cannot read the revised PR head: %w", err) }
		if _, err := p.d.Reviews.Prepare(ctx, run, repos[i], pr.HeadRefOID); err != nil { return fmt.Errorf("cannot prepare revised document approval: %w", err) }
	}
	if err := p.postCard(ctx, run, ref, text); err != nil {
		return err
	}
	prCards{slack: p.d.Slack, ownerID: p.d.OwnerID}.redraw(ctx, run, repos[i], prCardReplaced, "")
	return nil
}

// Manual posts a manual checklist to the thread with an @mention of the owner.
func (p *PROpen) Manual(ctx context.Context, key domain.IssueKey, checklist string) error {
	defer p.d.Guard.LockRun(key)()
	run, err := p.activeRun(ctx, key)
	if err != nil {
		return err
	}
	return p.mention(ctx, run, fmt.Sprintf("Manual checks before you merge:\n%s", checklist))
}

func (p *PROpen) activeRun(ctx context.Context, key domain.IssueKey) (domain.Run, error) {
	run, err := p.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return domain.Run{}, fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return domain.Run{}, fmt.Errorf("run %s has ended", key)
	}
	return run, nil
}

func (p *PROpen) mention(ctx context.Context, run domain.Run, text string) error {
	if err := p.d.Slack.Mention(ctx, run.ChannelID, run.ThreadTS, p.d.OwnerID, text); err != nil {
		return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	if err := p.d.Runs.SetLastPostAt(ctx, run.IssueKey, p.d.Now()); err != nil {
		return fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
	}
	return nil
}

func prOpenText(prURL string, verdict domain.Verdict) string {
	return withManualChecks(fmt.Sprintf("✅ PR ready: %s", prURL), verdict)
}

func reworkText(prURL, summary string, verdict domain.Verdict) string {
	version := ""
	if verdict.SHA != "" {
		version = fmt.Sprintf(" (%s)", domain.ShortSHA(verdict.SHA))
	}
	return withManualChecks(fmt.Sprintf("🔁 Rework done%s: %s\n%s", version, summary, prURL), verdict)
}

func withManualChecks(text string, verdict domain.Verdict) string {
	var b strings.Builder
	b.WriteString(text)
	if len(verdict.Manual) > 0 {
		b.WriteString("\nCheck by hand before you merge:")
		for _, m := range verdict.Manual {
			fmt.Fprintf(&b, "\n• %s", m)
		}
	}
	return b.String()
}
