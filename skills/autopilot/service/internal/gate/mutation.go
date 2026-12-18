package gate

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

// mutationCheck is check (e): runs mutation testing on changed files matching critical modules as a non-blocking
// diagnostic. No matching critical module, no mutable code, or no viable mutant is n/a.
func mutationCheck(ctx context.Context, det Detected, dirs profile.Dirs, compare, sha, testRel string) domain.CheckResult {
	files, err := changedFiles(ctx, dirs.Repo, compare, sha)
	if err != nil {
		if ctx.Err() != nil {
			return stepResult(ctx, CheckMutation, err)
		}
		return domain.CheckResult{Name: CheckMutation, Status: domain.CheckDiagnostic, Detail: fmt.Sprintf("could not run mutation: %s", err)}
	}
	files = filterCriticalFilesInDir(files, det.CriticalModules, testRel)
	if len(files) == 0 {
		return domain.CheckResult{Name: CheckMutation, Status: domain.CheckNotApplicable, Detail: "no changed file in critical modules"}
	}
	m, err := det.Profile.Mutation(ctx, dirs, files)
	if err != nil {
		if ctx.Err() != nil {
			return stepResult(ctx, CheckMutation, err)
		}
		return domain.CheckResult{Name: CheckMutation, Status: domain.CheckDiagnostic, Detail: fmt.Sprintf("could not run mutation: %s", err)}
	}
	detected := m.Killed + m.TimedOut
	scored := detected + m.Survived + m.NoCoverage
	switch {
	case m.Status == profile.StatusTimeBoxHit:
		return domain.CheckResult{Name: CheckMutation, Status: domain.CheckDiagnostic,
			Detail: fmt.Sprintf("mutation timed out after %s (%d of %d mutants killed when it stopped)", m.TimeBox, detected, scored)}
	case m.Status == profile.StatusNotApplicable:
		return domain.CheckResult{Name: CheckMutation, Status: domain.CheckNotApplicable, Detail: "no mutable code in the changed files"}
	case scored == 0:
		return domain.CheckResult{Name: CheckMutation, Status: domain.CheckNotApplicable, Detail: fmt.Sprintf("no viable mutant (%d invalid)", m.Invalid)}
	}
	score := 100 * float64(detected) / float64(scored)
	return domain.CheckResult{Name: CheckMutation, Status: domain.CheckDiagnostic,
		Detail: fmt.Sprintf("score %.1f%% (%d of %d mutants killed)", score, detected, scored)}
}

func filterCriticalFiles(files, modules []string) []string {
	return filterCriticalFilesInDir(files, modules, "")
}

func filterCriticalFilesInDir(files, modules []string, testRel string) []string {
	if slices.Contains(modules, "*") {
		return files
	}
	cleanRel := ""
	if strings.TrimSpace(testRel) != "" {
		c := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(filepath.Clean(testRel)), "./"), "/")
		if c != "" && c != "." {
			cleanRel = c
		}
	}
	var matched []string
	for _, f := range files {
		subPath := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(f)), "./")
		repoPath := subPath
		if cleanRel != "" {
			repoPath = fmt.Sprintf("%s/%s", cleanRel, subPath)
		}
		for _, mod := range modules {
			if matchesCriticalPrefix(repoPath, mod) || matchesCriticalPrefix(subPath, mod) {
				matched = append(matched, f)
				break
			}
		}
	}
	return matched
}

func matchesCriticalPrefix(candidate, mod string) bool {
	return candidate == mod || strings.HasPrefix(candidate, fmt.Sprintf("%s/", mod))
}

// changedFiles lists the files in dir that the change since its merge base with compare adds or modifies, relative
// to dir: the test folder of a repo can be one of its subfolders.
func changedFiles(ctx context.Context, dir, compare, sha string) ([]string, error) {
	raw, err := gitRaw(ctx, dir, "diff", "--name-only", "-z", "--relative", "--no-renames", "--diff-filter=d", "--end-of-options", fmt.Sprintf("%s...%s", compare, sha))
	if err != nil {
		return nil, fmt.Errorf("cannot list the changed files: %w", err)
	}
	return splitZ(raw), nil
}
