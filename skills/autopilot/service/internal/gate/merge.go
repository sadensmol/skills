package gate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

// the checks of the light gate of a catch-up merge, in the order its verdict lists them.
const (
	CheckMergeGate     = "merge-gate"
	CheckBuild         = "build"
	CheckResolvedTests = "resolved-tests"
)

// MergeCommit is a commit with two parents and the files it resolved: those whose content differs from every parent.
type MergeCommit struct {
	SHA      string
	First    string
	Second   string
	Resolved []string
}

// ReadMerge reads the commit sha of checkout; ok is false when it does not have exactly two parents.
func ReadMerge(ctx context.Context, checkout, sha string) (MergeCommit, bool, error) {
	if !shaPattern.MatchString(sha) {
		return MergeCommit{}, false, fmt.Errorf("%w: --sha %q is not a commit SHA in lowercase hex", ErrRefused, sha)
	}
	line, err := git(ctx, checkout, "rev-list", "--parents", "-n", "1", "--end-of-options", sha)
	if err != nil {
		return MergeCommit{}, false, fmt.Errorf("cannot read the parents of %s: %w", sha, err)
	}
	commits := strings.Fields(line)
	if len(commits) != 3 {
		return MergeCommit{}, false, nil
	}
	raw, err := gitRaw(ctx, checkout, "diff-tree", "-r", "--cc", "--name-only", "--no-commit-id", "-z", "--end-of-options", commits[0])
	if err != nil {
		return MergeCommit{}, false, fmt.Errorf("cannot list the files that %s resolved: %w", sha, err)
	}
	return MergeCommit{SHA: commits[0], First: commits[1], Second: commits[2], Resolved: splitZ(raw)}, true, nil
}

// OnBranches reports whether commit is in one of branches on origin; each branch is fetched first.
func OnBranches(ctx context.Context, checkout, commit string, branches []string) (bool, error) {
	for _, branch := range branches {
		tip, err := fetchDefault(ctx, checkout, branch)
		if err != nil {
			return false, err
		}
		_, err = git(ctx, checkout, "merge-base", "--is-ancestor", commit, tip)
		if err == nil {
			return true, nil
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return false, fmt.Errorf("cannot check whether %s is in origin/%s: %w", commit, branch, err)
		}
	}
	return false, nil
}

// MergeData is what one light gate of a catch-up merge needs.
type MergeData struct {
	// Checkout is the run's worktree of the repo; its HEAD must be SHA and its tree clean.
	Checkout  string
	SHA       string
	Overrides map[string]string
	// Resolved are the repo-relative files that the merge resolved; the tests of their folders run.
	Resolved []string
	// Out takes the reports and logs; it is emptied first.
	Out string
}

// Merge is the light gate of a catch-up merge: the profile's build step, and one run of the tests in the folders of
// the resolved files. No full suite, repeat, test count, diff coverage or mutation runs.
func (g *Gate) Merge(ctx context.Context, d MergeData) (Result, error) {
	sha, err := refuseUnlessAt(ctx, d.Checkout, d.SHA)
	if err != nil {
		return Result{}, err
	}
	out, err := emptyFolder(d.Out)
	if err != nil {
		return Result{}, err
	}
	boxCtx, cancel := context.WithTimeout(ctx, g.d.Timeout)
	defer cancel()
	trees, err := newScratch(d.Checkout)
	if err != nil {
		return Result{}, err
	}
	defer trees.remove(ctx)
	build, tests := g.mergeChecks(boxCtx, trees, sha, out, d)
	if ctx.Err() != nil {
		return Result{}, fmt.Errorf("merge gate of %s stopped: %w", sha, ctx.Err())
	}
	return Result{SHA: sha, Checks: []domain.CheckResult{build, tests}}, nil
}

func (g *Gate) mergeChecks(ctx context.Context, trees *scratch, sha, out string, d MergeData) (domain.CheckResult, domain.CheckResult) {
	head, err := trees.add(ctx, "head", sha)
	if err != nil {
		return stepResult(ctx, CheckBuild, err), stepResult(ctx, CheckResolvedTests, err)
	}
	dir, err := profile.TestDir(head, d.Overrides)
	if err != nil {
		return stepResult(ctx, CheckBuild, err), stepResult(ctx, CheckResolvedTests, err)
	}
	det, err := g.d.Detect(dir, d.Overrides)
	if err != nil {
		err = fmt.Errorf("cannot detect the test profile: %w", err)
		return stepResult(ctx, CheckBuild, err), stepResult(ctx, CheckResolvedTests, err)
	}
	build := buildCheck(ctx, det, profile.Dirs{Repo: dir, Out: filepath.Join(out, "build")}, sha)
	if build.Status == domain.CheckFail || build.Status == domain.CheckCouldNotRun {
		return build, domain.CheckResult{Name: CheckResolvedTests, Status: build.Status, Detail: "not run: build failed"}
	}
	return build, resolvedTestsCheck(ctx, det, profile.Dirs{Repo: dir, Out: filepath.Join(out, "resolved")}, folders(head, dir, d.Resolved))
}

func buildCheck(ctx context.Context, det Detected, dirs profile.Dirs, sha string) domain.CheckResult {
	if det.Language == profile.LanguageNode {
		if _, err := os.Stat(filepath.Join(dirs.Repo, "tsconfig.json")); errors.Is(err, os.ErrNotExist) {
			return domain.CheckResult{Name: CheckBuild, Status: domain.CheckNotApplicable, Detail: "no tsconfig.json: the profile has no type-check step"}
		}
	}
	if err := os.MkdirAll(dirs.Out, 0o755); err != nil {
		return stepResult(ctx, CheckBuild, fmt.Errorf("cannot create report folder: %w", err))
	}
	if err := det.Profile.Validate(ctx, dirs); err != nil {
		return domain.CheckResult{Name: CheckBuild, Status: domain.CheckFail, Detail: err.Error()}
	}
	return domain.CheckResult{Name: CheckBuild, Status: domain.CheckPass, Detail: fmt.Sprintf("builds at %s", domain.ShortSHA(sha))}
}

// folders are the folders of the resolved files that lie in the test folder dir of the tree head, relative to dir.
func folders(head, dir string, resolved []string) []string {
	seen := map[string]bool{}
	var list []string
	for _, file := range resolved {
		rel, err := filepath.Rel(dir, filepath.Join(head, filepath.FromSlash(file)))
		if err != nil || rel == ".." || strings.HasPrefix(rel, fmt.Sprintf("..%c", filepath.Separator)) {
			continue
		}
		folder := path.Dir(filepath.ToSlash(rel))
		if !seen[folder] {
			seen[folder] = true
			list = append(list, folder)
		}
	}
	return list
}

func resolvedTestsCheck(ctx context.Context, det Detected, dirs profile.Dirs, folders []string) domain.CheckResult {
	if len(folders) == 0 {
		return domain.CheckResult{Name: CheckResolvedTests, Status: domain.CheckNotApplicable, Detail: "the merge resolved no file in the test folder"}
	}
	selective, ok := det.Profile.(interface {
		FolderTests(context.Context, profile.Dirs, []string) (profile.TestRun, error)
	})
	if !ok {
		return domain.CheckResult{Name: CheckResolvedTests, Status: domain.CheckCouldNotRun, Detail: "the profile cannot run the tests of single folders"}
	}
	if err := os.MkdirAll(dirs.Out, 0o755); err != nil {
		return stepResult(ctx, CheckResolvedTests, fmt.Errorf("cannot create report folder: %w", err))
	}
	run, err := selective.FolderTests(ctx, dirs, folders)
	if errors.Is(err, profile.ErrNoTests) {
		return domain.CheckResult{Name: CheckResolvedTests, Status: domain.CheckNotApplicable,
			Detail: fmt.Sprintf("no test file in the folders of the resolved files: %s", strings.Join(folders, ", "))}
	}
	if err != nil {
		return stepResult(ctx, CheckResolvedTests, err)
	}
	cases, err := readJUnit(run.JUnit)
	if err != nil {
		return stepResult(ctx, CheckResolvedTests, &profile.CouldNotRunError{Step: "JUnit report of the resolved tests", Err: err})
	}
	check := testsPassCheck(run.ExitCode, newJUnitResults(cases, det.Profile, dirs.Repo))
	check.Name = CheckResolvedTests
	if check.Status == domain.CheckPass {
		check.Detail = fmt.Sprintf("%s in the folders of the resolved files: %s", check.Detail, strings.Join(folders, ", "))
	}
	return check
}
