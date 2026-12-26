package gate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// networkAddress matches a host IP or localhost with a port, such as a random httptest server address in a subtest name.
var networkAddress = regexp.MustCompile(`(?:\d{1,3}(?:\.\d{1,3}){3}|\[[0-9A-Fa-f:.]+\]|localhost):\d+`)

// normalizeTestID replaces each network address with a port by one placeholder, so names stay equal across runs.
func normalizeTestID(id string) string {
	return networkAddress.ReplaceAllString(id, "<addr>")
}

// testCountCheck is check (f): no new skip marker exists, and a lower test count than the merge base is allowed only
// when every removed base test is listed with a reason in run/deleted-tests.json.
func (r *gateRun) testCountCheck(ctx context.Context, det Detected, compare string, head junitResults) domain.CheckResult {
	mergeBase, err := git(ctx, r.d.Checkout, "merge-base", "--end-of-options", r.sha, compare)
	if err != nil {
		return stepResult(ctx, CheckTestCount, fmt.Errorf("cannot find the merge base of %s and origin/%s: %w", r.sha, r.d.DefaultBranch, err))
	}
	baseResults, err := r.baseTestResults(ctx, mergeBase)
	if err != nil {
		return stepResult(ctx, CheckTestCount, err)
	}
	markers, err := addedSkipMarkers(ctx, r.d.Checkout, compare, r.sha, det.SkipMarkers)
	if err != nil {
		return stepResult(ctx, CheckTestCount, err)
	}
	var problems []string
	deleted, delErr := engine.LoadDeletedTests(r.d.RunBase)
	hasDeleted := true
	if errors.Is(delErr, os.ErrNotExist) {
		hasDeleted = false
	} else if delErr != nil {
		problems = append(problems, delErr.Error())
	}
	named := 0
	if head.ran < baseResults.ran {
		removed := removedTests(baseResults, head)
		switch {
		case !hasDeleted:
			if len(removed) > 0 {
				problems = append(problems, fmt.Sprintf("%d tests on the head, %d on %s at the merge base %s; list removed tests with reasons in run/deleted-tests.json: %s",
					head.ran, baseResults.ran, r.d.DefaultBranch, mergeBase, strings.Join(removed, ", ")))
			} else {
				problems = append(problems, fmt.Sprintf("%d tests on the head, %d on %s at the merge base %s", head.ran, baseResults.ran, r.d.DefaultBranch, mergeBase))
			}
		case delErr == nil:
			listed := make(map[string]bool, len(deleted.Deletions))
			for _, item := range deleted.Deletions {
				listed[normalizeTestID(item.JUnitName)] = true
			}
			var unlisted []string
			for _, id := range removed {
				if !listed[id] {
					unlisted = append(unlisted, id)
				}
			}
			if len(unlisted) > 0 {
				problems = append(problems, fmt.Sprintf("%d tests on the head, %d on %s at the merge base %s; unlisted removed tests: %s",
					head.ran, baseResults.ran, r.d.DefaultBranch, mergeBase, strings.Join(unlisted, ", ")))
			} else {
				named = len(removed)
			}
		}
	}
	for _, at := range markers {
		problems = append(problems, fmt.Sprintf("new skip marker at %s", at))
	}
	if len(problems) > 0 {
		return domain.CheckResult{Name: CheckTestCount, Status: domain.CheckFail, Detail: strings.Join(problems, "; ")}
	}
	if named > 0 {
		return domain.CheckResult{Name: CheckTestCount, Status: domain.CheckPass,
			Detail: fmt.Sprintf("%d tests on the head, %d on %s at the merge base %s, %d named deletions, no new skip marker", head.ran, baseResults.ran, r.d.DefaultBranch, mergeBase, named)}
	}
	return domain.CheckResult{Name: CheckTestCount, Status: domain.CheckPass,
		Detail: fmt.Sprintf("%d tests on the head, %d on %s at the merge base %s, no new skip marker", head.ran, baseResults.ran, r.d.DefaultBranch, mergeBase)}
}

// removedTests compares the active test counts by normalized name, so each base test needs its own head match.
func removedTests(base, head junitResults) []string {
	baseCounts := normalizedCounts(base.activeCounts)
	headCounts := normalizedCounts(head.activeCounts)
	var removed []string
	for id, baseCount := range baseCounts {
		if baseCount > headCounts[id] {
			removed = append(removed, id)
		}
	}
	slices.Sort(removed)
	return removed
}

func normalizedCounts(counts map[string]int) map[string]int {
	normalized := make(map[string]int, len(counts))
	for id, count := range counts {
		normalized[normalizeTestID(id)] += count
	}
	return normalized
}

// baseTestResults runs the tests of the base commit; a default branch with no test profile has no tests.
func (r *gateRun) baseTestResults(ctx context.Context, compare string) (junitResults, error) {
	dir, err := r.trees.add(ctx, "base", compare)
	if err != nil {
		return junitResults{}, err
	}
	// the base tests the folder of the head; a folder with no profile there yet has no tests
	dirs := profile.Dirs{Repo: filepath.Join(dir, r.testRel), Out: filepath.Join(r.out, "base")}
	_, _, results, err := r.gate.countRun(ctx, dirs, r.d.Overrides)
	if errors.Is(err, profile.ErrNoProfile) {
		return junitResults{}, nil
	}
	if err != nil {
		return junitResults{}, err
	}
	return results, nil
}

// addedSkipMarkers lists file:line of every added line, since the merge base with compare, that holds a marker.
func addedSkipMarkers(ctx context.Context, dir, compare, sha string, markers []*regexp.Regexp) ([]string, error) {
	raw, err := gitRaw(ctx, dir, "diff", "-U0", "--no-renames", "--no-color", "--no-ext-diff", "--end-of-options", fmt.Sprintf("%s...%s", compare, sha))
	if err != nil {
		return nil, fmt.Errorf("cannot read the diff: %w", err)
	}
	var found []string
	file, line := "", 0
	scanner := bufio.NewScanner(strings.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		text := scanner.Text()
		switch {
		case strings.HasPrefix(text, "+++ "):
			file = strings.TrimPrefix(strings.TrimPrefix(text, "+++ "), "b/")
		case strings.HasPrefix(text, "@@"):
			m := hunkHeader.FindStringSubmatch(text)
			if m == nil {
				return nil, fmt.Errorf("cannot read the diff hunk header %q", text)
			}
			if line, err = strconv.Atoi(m[1]); err != nil {
				return nil, fmt.Errorf("cannot read the diff hunk header %q: %w", text, err)
			}
		case strings.HasPrefix(text, "+"):
			for _, marker := range markers {
				if marker.MatchString(text[1:]) {
					found = append(found, fmt.Sprintf("%s:%d", file, line))
					break
				}
			}
			line++
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("cannot read the diff: %w", err)
	}
	return found, nil
}
