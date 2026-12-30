package usecase

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/transcript"
)

// maxCatchUpMerges bounds the chain of light merge gates followed back to the reviewed commit.
const maxCatchUpMerges = 50

// IVerdictHistory reads the latest gate verdict of a repo and the verdict at one commit.
type IVerdictHistory interface {
	Latest(ctx context.Context, key domain.IssueKey, repo string) (domain.Verdict, error)
	FindBySHA(ctx context.Context, key domain.IssueKey, repo, sha string) (domain.Verdict, error)
}

// reviewedSHA is the commit whose review covers verdict: its own SHA for a full gate, or for a light merge gate the
// reviewed commit behind its gated first parent.
func reviewedSHA(ctx context.Context, verdicts IVerdictHistory, verdict domain.Verdict) (string, error) {
	for range maxCatchUpMerges {
		if verdict.MergeParent == "" {
			return verdict.SHA, nil
		}
		parent, err := verdicts.FindBySHA(ctx, verdict.IssueKey, verdict.Repo, verdict.MergeParent)
		if err != nil {
			return "", fmt.Errorf("cannot read the gate of the merge parent %s: %w", domain.ShortSHA(verdict.MergeParent), err)
		}
		if !parent.Passed() {
			return "", fmt.Errorf("the gate of the merge parent %s did not pass", domain.ShortSHA(verdict.MergeParent))
		}
		verdict = parent
	}
	return "", fmt.Errorf("more than %d catch-up merges in a row", maxCatchUpMerges)
}

// reviewPassed reports whether one of the run's reviewer reports, the newest first, is a PASS of repo at sha.
func reviewPassed(ctx context.Context, review func(context.Context, transcript.ReviewData) (domain.NativeAudit, error), run domain.Run, repo, sha string) bool {
	reports, err := filepath.Glob(filepath.Join(engine.RunFolder(run.WorktreeBase), "reviewer-*.md"))
	if err != nil {
		return false
	}
	for i := len(reports) - 1; i >= 0; i-- {
		if _, err := review(ctx, transcript.ReviewData{Run: run, Report: reports[i], Repo: repo, SHA: sha, Verdict: "PASS"}); err == nil {
			return true
		}
	}
	return false
}

// mergeGate runs the light gate on a catch-up merge at sha and stores its verdict; ok is false when a condition of
// the light gate does not hold, and the full gate runs instead.
func (g *Gate) mergeGate(ctx context.Context, t gateTarget, repo domain.RunRepo, sha string) (domain.Verdict, bool, error) {
	merge, parent, why := g.catchUpMerge(ctx, t, repo, sha)
	if why != "" {
		log.Debug().Ctx(ctx).Msgf("gate of %s in run %s at %s runs in full: %s", t.repo.Name, t.run.IssueKey, sha, why)
		return domain.Verdict{}, false, nil
	}
	result, err := g.d.Checker.Merge(ctx, gate.MergeData{
		Checkout: t.checkout, SHA: sha, Overrides: t.repo.ProfileOverrides, Resolved: merge.Resolved,
		Out: filepath.Join(engine.RunFolder(t.run.WorktreeBase), "gate", t.repo.Name),
	})
	if err != nil {
		return domain.Verdict{}, true, fmt.Errorf("cannot run the merge gate for %s in run %s: %w", t.repo.Name, t.run.IssueKey, err)
	}
	check := domain.CheckResult{Name: gate.CheckMergeGate, Status: domain.CheckPass, Detail: fmt.Sprintf(
		"catch-up merge of %s onto gated %s; resolved files: %d", domain.ShortSHA(merge.Second), domain.ShortSHA(merge.First), len(merge.Resolved))}
	now := g.d.Now()
	verdict := domain.Verdict{
		IssueKey: t.run.IssueKey, Repo: t.repo.Name, SHA: result.SHA, MergeParent: merge.First,
		Checks: append([]domain.CheckResult{check}, result.Checks...), Manual: parent.Manual, RedReProofs: parent.RedReProofs, CreatedAt: now,
	}
	if err := g.d.Verdicts.Save(ctx, verdict, now); err != nil {
		return domain.Verdict{}, true, err
	}
	return verdict, true, nil
}

// catchUpMerge checks every condition of the light gate; why names the first that fails, and is "" when all hold.
// It fails closed: an error on the way is a failed condition.
func (g *Gate) catchUpMerge(ctx context.Context, t gateTarget, repo domain.RunRepo, sha string) (gate.MergeCommit, domain.Verdict, string) {
	merge, ok, err := gate.ReadMerge(ctx, t.checkout, sha)
	if err != nil {
		return gate.MergeCommit{}, domain.Verdict{}, err.Error()
	}
	if !ok {
		return gate.MergeCommit{}, domain.Verdict{}, "the commit is no merge of two parents"
	}
	first := domain.ShortSHA(merge.First)
	parent, err := g.d.Verdicts.FindBySHA(ctx, t.run.IssueKey, t.repo.Name, merge.First)
	if err != nil {
		return merge, parent, fmt.Sprintf("the first parent %s has no gate verdict: %v", first, err)
	}
	if !parent.Passed() {
		return merge, parent, fmt.Sprintf("the gate of the first parent %s did not pass", first)
	}
	if g.d.Review == nil {
		return merge, parent, "the service cannot verify reviews"
	}
	reviewed, err := reviewedSHA(ctx, g.d.Verdicts, parent)
	if err != nil {
		return merge, parent, err.Error()
	}
	if !reviewPassed(ctx, g.d.Review, t.run, t.repo.Name, reviewed) {
		return merge, parent, fmt.Sprintf("no reviewer PASS at %s", domain.ShortSHA(reviewed))
	}
	if len(merge.Unexplained) > 0 {
		return merge, parent, fmt.Sprintf("the merge changed files that had no conflict: %s", strings.Join(merge.Unexplained, ", "))
	}
	onDefault, err := gate.OnBranches(ctx, t.checkout, merge.Second, []string{t.repo.DefaultBranch})
	if err != nil {
		return merge, parent, err.Error()
	}
	if !onDefault {
		if why := g.stackParentPassed(ctx, t, repo, merge.Second); why != "" {
			return merge, parent, why
		}
	}
	owned, err := qaOwnedFiles(t.run, repo)
	if err != nil {
		return merge, parent, err.Error()
	}
	for _, file := range merge.Resolved {
		for _, qa := range owned {
			if engine.SameFile(file, qa) {
				return merge, parent, fmt.Sprintf("the merge resolved the QA proof file %s", file)
			}
		}
	}
	return merge, parent, ""
}

// stackParentPassed checks a second parent that is not on the default branch: it must be a commit that the stack
// parent's run gated and reviewed, and that run must still own the open PR the stack names. A branch that a run
// merely named as its PR base is no trust anchor. why is "" when all of that holds.
func (g *Gate) stackParentPassed(ctx context.Context, t gateTarget, repo domain.RunRepo, second string) string {
	short := domain.ShortSHA(second)
	stack := repo.Stack
	if stack.IssueKey == "" || stack.PRURL == "" {
		return fmt.Sprintf("the second parent %s is not on %s and the PR is stacked on no registered PR", short, t.repo.DefaultBranch)
	}
	parentRun, err := g.d.Runs.FindByKey(ctx, stack.IssueKey)
	if err != nil || !parentRun.EndedAt.IsZero() {
		return fmt.Sprintf("the stack parent %s is no active run", stack.IssueKey)
	}
	repos, err := g.d.Runs.Repos(ctx, stack.IssueKey)
	if err != nil || !slices.ContainsFunc(repos, func(r domain.RunRepo) bool {
		return r.Repo == t.repo.Name && r.PRURL == stack.PRURL && r.Watch.State == prOpen
	}) {
		return fmt.Sprintf("the stack parent %s no longer has the open PR %s", stack.IssueKey, stack.PRURL)
	}
	verdict, err := g.d.Verdicts.FindBySHA(ctx, stack.IssueKey, t.repo.Name, second)
	if err != nil || !verdict.Passed() {
		return fmt.Sprintf("the second parent %s has no gate PASS in the stack parent %s", short, stack.IssueKey)
	}
	reviewed, err := reviewedSHA(ctx, g.d.Verdicts, verdict)
	if err != nil {
		return err.Error()
	}
	if !reviewPassed(ctx, g.d.Review, parentRun, t.repo.Name, reviewed) {
		return fmt.Sprintf("the second parent %s has no reviewer PASS in the stack parent %s", short, stack.IssueKey)
	}
	return ""
}

// qaOwnedFiles are the QA proof files of the repo: those of its red proof and of the run's QA manifest.
func qaOwnedFiles(run domain.Run, repo domain.RunRepo) ([]string, error) {
	manifest, err := engine.LoadQATestManifest(run.WorktreeBase)
	if err != nil {
		return nil, fmt.Errorf("cannot read the QA manifest: %w", err)
	}
	files := append(manifest.AllOwnedFiles(), repo.RedQAFiles...)
	for _, test := range repo.RedCriteriaTests {
		if test.File != "" {
			files = append(files, test.File)
		}
	}
	return files, nil
}
