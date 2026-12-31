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
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

// IPRMergeGit reads and merges pull requests.
type IPRMergeGit interface {
	View(ctx context.Context, prURL string) (gh.PullRequest, error)
	ReviewComments(ctx context.Context, ref gh.PRRef) ([]gh.ReviewComment, error)
	MergeMethod(ctx context.Context, ref gh.PRRef) (string, error)
	Merge(ctx context.Context, d gh.MergeData) error
}

// IPRMergeRuns is the part of the run store that a merge uses.
type IPRMergeRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	ListActive(ctx context.Context) ([]domain.Run, error)
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
	SetLastPostAt(ctx context.Context, key domain.IssueKey, at time.Time) error
	SetMergeWanted(ctx context.Context, key domain.IssueKey, repo string, wanted bool, now time.Time) error
	SetAutoMergeWanted(ctx context.Context, key domain.IssueKey, repo, sha string, now time.Time) error
	SetOwnerMergeWanted(ctx context.Context, key domain.IssueKey, repo, sha string, now time.Time) error
	SetClickMergeWanted(ctx context.Context, key domain.IssueKey, repo, sha string, now time.Time) error
	SetMergeAfter(ctx context.Context, key domain.IssueKey, repo, parent string, now time.Time) error
	SetBuildSkipped(ctx context.Context, key domain.IssueKey, repo string, now time.Time) error
}

// IPRMergeSlack is the part of the Slack poster that a merge uses.
type IPRMergeSlack interface {
	IStatusSlack
	IPRCardSlack
}

type PRMergeData struct {
	FixtureCheck func(context.Context, domain.IssueKey, string, string) error
	// Registry tells whether a held merge is an auto merge, which keeps its head commit.
	Registry config.Registry
	GH IPRMergeGit
	// OwnerID is mentioned on the PR card, as when it was posted.
	OwnerID string
	Slack   IPRMergeSlack
	Runs    IPRMergeRuns
	// TestPages keeps the Test button on a card whose buttons come back.
	TestPages TestPages
	Reviews IReviewApproval
	Verdicts IPROpenVerdicts
	// After runs f once d has passed; it ends the batch window of a fresh merge. Nil merges at once.
	After func(d time.Duration, f func())
	Now       func() time.Time
}

// MergeBatchWindow is how long a fresh merge waits for the PRs above it in its repo to join its batch.
const MergeBatchWindow = 2 * time.Minute

type IReviewApproval interface {
	Enabled(run domain.Run, repo string) bool
	Require(ctx context.Context, run domain.Run, repo domain.RunRepo, head string) error
}

// PRMerge merges a run's PR on the owner's click. It only merges: the PR watch sees the merge and finishes the run,
// as it does for a merge on GitHub.
type PRMerge struct {
	d PRMergeData
}

func NewPRMerge(d PRMergeData) *PRMerge {
	return &PRMerge{d: d}
}

// Merge takes a click on the Merge button of a PR card. The click counts only when the run of the issue key is
// active, lives in the channel of the card and has a PR with that URL; any other click changes nothing.
// A counted click shows Merging… on the card in place of its buttons. A PR that conflicts with its base branch is
// not a failure: the card says so, the PR watch points the run at the conflict and merges the PR once it is clean.
// Any other failed merge brings the buttons back and is told in the thread.
func (m *PRMerge) Merge(ctx context.Context, click controllerslack.MergeClick) error {
	run, err := m.d.Runs.FindByKey(ctx, domain.IssueKey(click.IssueKey))
	if errors.Is(err, domain.ErrNotFound) {
		log.Info().Ctx(ctx).Msgf("ignored a merge of unknown run %s", click.IssueKey)
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", click.IssueKey, err)
	}
	if !run.EndedAt.IsZero() || run.ChannelID != click.ChannelID {
		log.Info().Ctx(ctx).Msgf("ignored a merge of run %s from channel %s", click.IssueKey, click.ChannelID)
		return nil
	}
	repos, err := m.d.Runs.Repos(ctx, run.IssueKey)
	if err != nil {
		return fmt.Errorf("cannot read the repos of run %s: %w", run.IssueKey, err)
	}
	i := slices.IndexFunc(repos, func(r domain.RunRepo) bool { return r.PRURL == click.PRURL })
	if i < 0 {
		log.Info().Ctx(ctx).Msgf("ignored a merge of %s: not a PR of run %s", click.PRURL, run.IssueKey)
		return nil
	}
	repo := repos[i]
	// the owner wants the PR as it is now, whatever commit an auto merge waits for, and its catch-up merges too
	repo.MergeWantedSHA = ""
	repo.MergeWantedCatchUp = true
	if click.MessageTS != "" {
		repo.PRCard.TS = click.MessageTS
	}
	return m.MergeRepo(ctx, run, repo)
}

func (m *PRMerge) Request(ctx context.Context, key domain.IssueKey, name, sha string) error {
	if sha == "" { return errors.New("publication requires the exact approved PR head") }
	run, err := m.d.Runs.FindByKey(ctx, key)
	if err != nil { return fmt.Errorf("cannot find publication run: %w", err) }
	if !run.EndedAt.IsZero() { return errors.New("publication run has ended") }
	repos, err := m.d.Runs.Repos(ctx, key)
	if err != nil { return fmt.Errorf("cannot read publication repos: %w", err) }
	i := slices.IndexFunc(repos, func(repo domain.RunRepo) bool { return repo.Repo == name && repo.PRURL != "" })
	if i < 0 { return errors.New("publication requires the run's registered PR and repo") }
	repo := repos[i]
	ref, err := gh.ParsePRURL(repo.PRURL)
	if err != nil { return fmt.Errorf("cannot read registered publication PR: %w", err) }
	if ref.Repo != name || repo.Watch.State == "merged" || repo.Watch.State == "closed" { return errors.New("publication requires the repo's registered open PR") }
	if m.d.Verdicts == nil { return errors.New("native publication requires the service's gate verdict reader") }
	verdict, err := m.d.Verdicts.Latest(ctx, key, name)
	if err != nil { return fmt.Errorf("cannot read the publication gate verdict: %w", err) }
	if verdict.SHA != sha || !verdict.Passed() || len(verdict.Checks) == 0 { return errors.New("publication requires gate PASS at the exact authorized head") }
	pr, err := m.d.GH.View(ctx, ref.URL())
	if err != nil { return fmt.Errorf("cannot verify publication head: %w", err) }
	if pr.State != "OPEN" || pr.HeadRefOID != sha { return errors.New("publication refuses a closed PR or a head different from the authorized SHA") }
	repo.MergeWantedSHA = sha
	repo.MergeWantedCatchUp = false
	return m.MergeRepo(ctx, run, repo)
}

// MergeRepo merges the PR of a repo of an active run, as a click on its Merge button does: its card, when it has
// one, shows the merge. Auto merge calls it when the PR is ready, with no card. A PR with an open PR of another run
// above it in its repo waits the batch window first, unless that PR waits to merge right after it already.
func (m *PRMerge) MergeRepo(ctx context.Context, run domain.Run, repo domain.RunRepo) error {
	return m.mergeRepo(ctx, run, repo, false)
}

// mergeRepo merges as MergeRepo does; windowDone says that the batch window of this merge has ended, so the merge
// waits no second window.
func (m *PRMerge) mergeRepo(ctx context.Context, run domain.Run, repo domain.RunRepo, windowDone bool) error {
	if m.d.FixtureCheck != nil {
		pr, err := m.d.GH.View(ctx, repo.PRURL)
		if err != nil { return fmt.Errorf("cannot verify fixture merge head: %w", err) }
		if repo.MergeWantedSHA != "" && repo.MergeWantedSHA != pr.HeadRefOID { return errors.New("fixture merge head changed after authorization") }
		if err := m.d.FixtureCheck(ctx, run.IssueKey, repo.Repo, pr.HeadRefOID); err != nil { return err }
		repo.MergeWantedSHA = pr.HeadRefOID
	}
	if m.d.Reviews != nil && m.d.Reviews.Enabled(run, repo.Repo) {
		pr, err := m.d.GH.View(ctx, repo.PRURL)
		if err != nil {
			return fmt.Errorf("cannot read the head for pre-merge document approval: %w", err)
		}
		if pr.State != "OPEN" || pr.HeadRefOID == "" {
			return errors.New("document approval needs an open PR with a known head")
		}
		if repo.MergeWantedSHA != "" && repo.MergeWantedSHA != pr.HeadRefOID {
			return errors.New("the PR head changed after the merge request")
		}
		if err := m.d.Reviews.Require(ctx, run, repo, pr.HeadRefOID); err != nil {
			if postErr := m.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, fmt.Sprintf("Did not merge: %s", err)); postErr != nil {
				log.Warn().Err(postErr).Msg("cannot post the document approval refusal")
			}
			return err
		}
		repo.MergeWantedSHA = pr.HeadRefOID
	}
	cards := prCards{slack: m.d.Slack, ownerID: m.d.OwnerID, testPages: m.d.TestPages, runs: m.d.Runs, gh: m.d.GH}
	held, err := mergeOrder{runs: m.d.Runs, slack: m.d.Slack, cards: cards, now: m.d.Now}.hold(ctx, run, repo, true)
	if err != nil {
		return err
	}
	if held {
		return m.keepWish(ctx, run, repo)
	}
	prURL := repo.PRURL
	ref, err := gh.ParsePRURL(prURL)
	if err != nil {
		return fmt.Errorf("cannot merge the PR of run %s: %w", run.IssueKey, err)
	}
	method, err := m.d.GH.MergeMethod(ctx, ref)
	skip := false
	if err == nil {
		batch := mergeBatch{registry: m.d.Registry, runs: m.d.Runs, gh: m.d.GH, verdicts: m.d.Verdicts, reviews: m.d.Reviews}
		var open bool
		skip, open = batch.plan(ctx, run, ref, method)
		if open && !skip && !windowDone && m.d.After != nil {
			head, headErr := m.authorizedHead(ctx, repo)
			if headErr == nil {
				return m.waitForBatch(ctx, run, repo, head, cards)
			}
			log.Warn().Ctx(ctx).Err(headErr).Msgf("merging %s of run %s without a batch window", prURL, run.IssueKey)
		}
	}
	cards.redraw(ctx, run, repo, prCardMerging, "")
	if err == nil {
		err = m.d.GH.Merge(ctx, gh.MergeData{URL: prURL, Method: method, HeadSHA: repo.MergeWantedSHA, SkipBuild: skip})
	}
	if err == nil {
		if !skip {
			return nil
		}
		if err := m.d.Runs.SetBuildSkipped(ctx, run.IssueKey, repo.Repo, m.d.Now()); err != nil {
			return fmt.Errorf("cannot store the skipped build of %s in run %s: %w", repo.Repo, run.IssueKey, err)
		}
		return nil
	}
	pr, viewErr := m.d.GH.View(ctx, prURL)
	if viewErr == nil && repo.MergeWantedSHA != "" && pr.HeadRefOID != repo.MergeWantedSHA {
		// a newer head needs a new authorization: the PR watch must not merge it for this one
		if err := m.d.Runs.SetMergeWanted(ctx, run.IssueKey, repo.Repo, false, m.d.Now()); err != nil {
			return fmt.Errorf("cannot drop the merge wish of %s in run %s: %w", repo.Repo, run.IssueKey, err)
		}
	} else if viewErr == nil && pr.Conflicting() {
		if repo.MergeWantedSHA == "" {
			if err := m.d.Runs.SetMergeWanted(ctx, run.IssueKey, repo.Repo, true, m.d.Now()); err != nil {
				return fmt.Errorf("cannot store the merge wish of %s in run %s: %w", repo.Repo, run.IssueKey, err)
			}
		}
		log.Info().Ctx(ctx).Msgf("%s of run %s conflicts with its base branch: merging it once the run resolves it", prURL, run.IssueKey)
		cards.redraw(ctx, run, repo, prCardConflict, "")
		return nil
	} else if viewErr != nil {
		log.Warn().Ctx(ctx).Err(viewErr).Msgf("cannot read %s of run %s after its merge failed", prURL, run.IssueKey)
	}
	cards.redraw(ctx, run, repo, "", "")
	log.Warn().Ctx(ctx).Err(err).Msgf("cannot merge %s of run %s", prURL, run.IssueKey)
	if err := m.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, slackpost.Escape(fmt.Sprintf("could not merge %s: %s", prURL, err))); err != nil {
		return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	if err := m.d.Runs.SetLastPostAt(ctx, run.IssueKey, m.d.Now()); err != nil {
		return fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
	}
	return nil
}

// authorizedHead is the head commit that the merge of repo may merge: the head a request or an auto merge pinned, else
// the head the PR has at the click.
func (m *PRMerge) authorizedHead(ctx context.Context, repo domain.RunRepo) (string, error) {
	if repo.MergeWantedSHA != "" {
		return repo.MergeWantedSHA, nil
	}
	pr, err := m.d.GH.View(ctx, repo.PRURL)
	if err != nil {
		return "", fmt.Errorf("cannot read the head of %s: %w", repo.PRURL, err)
	}
	if strings.ToLower(pr.State) != prOpen || pr.HeadRefOID == "" {
		return "", fmt.Errorf("%s is not open with a known head", repo.PRURL)
	}
	return pr.HeadRefOID, nil
}

// waitForBatch keeps the merge wish of a PR and merges it at head when the batch window ends, so that a click on a PR
// above it in the window makes both merge as one batch, and a head pushed during the window never merges.
func (m *PRMerge) waitForBatch(ctx context.Context, run domain.Run, repo domain.RunRepo, head string, cards prCards) error {
	if err := m.pinWish(ctx, run, repo, head); err != nil {
		return err
	}
	cards.redraw(ctx, run, repo, fmt.Sprintf("Merging in %d minutes, together with any other ready PR of this repo…", int(MergeBatchWindow.Minutes())), "")
	key, name := run.IssueKey, repo.Repo
	ctx = context.WithoutCancel(ctx)
	m.d.After(MergeBatchWindow, func() { m.endWindow(ctx, key, name, head) })
	log.Info().Ctx(ctx).Msgf("%s of run %s waits the batch window before its merge", repo.PRURL, key)
	return nil
}

// endWindow merges a PR whose batch window ended, pinned to head, when its run is still active and its merge is still
// wanted.
func (m *PRMerge) endWindow(ctx context.Context, key domain.IssueKey, name, head string) {
	run, err := m.d.Runs.FindByKey(ctx, key)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot find run %s at the end of its batch window", key)
		return
	}
	repos, err := m.d.Runs.Repos(ctx, key)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot read the repos of run %s at the end of its batch window", key)
		return
	}
	i := slices.IndexFunc(repos, func(r domain.RunRepo) bool { return r.Repo == name })
	if !run.EndedAt.IsZero() || i < 0 || !repos[i].MergeWanted || repos[i].Watch.State == prMerged || repos[i].Watch.State == prClosed {
		log.Info().Ctx(ctx).Msgf("the batch window of %s in run %s ended with no merge to make", name, key)
		return
	}
	if repos[i].MergeWantedSHA != head {
		log.Info().Ctx(ctx).Msgf("the batch window of %s in run %s ended for head %s, but its merge wish names another head", name, key, domain.ShortSHA(head))
		return
	}
	if err := m.mergeRepo(ctx, run, repos[i], true); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot merge %s of run %s after its batch window", name, key)
	}
}

// pinWish stores the merge wish of a PR that waits, pinned to head, so the PR watch merges only that head also after a
// restart: an auto merge as its own wish, a Merge click as the owner's click, which also covers a catch-up merge of
// head, and any other merge as the owner's exact head.
func (m *PRMerge) pinWish(ctx context.Context, run domain.Run, repo domain.RunRepo, head string) error {
	project, err := runProject(m.d.Registry, run)
	if err != nil {
		return err
	}
	if repo.MergeWantedSHA != "" && project.AutoMerge {
		return m.d.Runs.SetAutoMergeWanted(ctx, run.IssueKey, repo.Repo, head, m.d.Now())
	}
	if repo.MergeWantedCatchUp {
		return m.d.Runs.SetClickMergeWanted(ctx, run.IssueKey, repo.Repo, head, m.d.Now())
	}
	return m.d.Runs.SetOwnerMergeWanted(ctx, run.IssueKey, repo.Repo, head, m.d.Now())
}

// keepWish stores the merge wish of a PR that waits for a lower PR, so the PR watch merges it once it may: a merge
// pinned to a head commit only at that head, any other merge at the head it has then.
func (m *PRMerge) keepWish(ctx context.Context, run domain.Run, repo domain.RunRepo) error {
	if repo.MergeWantedSHA == "" {
		return m.d.Runs.SetMergeWanted(ctx, run.IssueKey, repo.Repo, true, m.d.Now())
	}
	return m.pinWish(ctx, run, repo, repo.MergeWantedSHA)
}

// RefreshCards draws the open PR cards of the active runs again, so a card posted by an older service shows the
// buttons this one has, such as the Test button.
func (m *PRMerge) RefreshCards(ctx context.Context) error {
	runs, err := m.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list the active runs: %w", err)
	}
	cards := prCards{slack: m.d.Slack, ownerID: m.d.OwnerID, testPages: m.d.TestPages}
	for _, run := range runs {
		repos, err := m.d.Runs.Repos(ctx, run.IssueKey)
		if err != nil {
			return fmt.Errorf("cannot read the repos of run %s: %w", run.IssueKey, err)
		}
		for _, repo := range repos {
			if repo.PRURL == "" || (repo.Watch.State != "" && repo.Watch.State != prOpen) {
				continue
			}
			if m.d.GH == nil {
				return errors.New("cannot refresh PR controls without a GitHub state reader")
			}
			pr, err := m.d.GH.View(ctx, repo.PRURL)
			if err != nil {
				return fmt.Errorf("cannot verify the PR state before refreshing its controls: %w", err)
			}
			state := ""
			switch strings.ToLower(pr.State) {
			case prOpen:
			case prMerged:
				state = prCardMerged
			case prClosed:
				state = prCardClosed
			default:
				return errors.New("cannot refresh controls for an unknown PR state")
			}
			current, err := m.d.Runs.FindByKey(ctx, run.IssueKey)
			if err != nil {
				return fmt.Errorf("cannot verify the run before refreshing its controls: %w", err)
			}
			if err := cards.update(ctx, current, repo, state, ""); err != nil {
				return fmt.Errorf("cannot refresh the PR card: %w", err)
			}
		}
	}
	return nil
}
