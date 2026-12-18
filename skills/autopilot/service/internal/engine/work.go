package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// WorkRole is who did the work that CheckWork judges.
type WorkRole string

const (
	// RoleBuilder writes everything but QA's test files.
	RoleBuilder WorkRole = "builder"
	// RoleQA writes only inside its zones.
	RoleQA WorkRole = "qa"
	// RoleReader plans or reviews: it writes nothing in a repo.
	RoleReader WorkRole = "reader"
)

// WorkData is the work of one subagent: the uncommitted changes of a repo since the commit it started from.
type WorkData struct {
	Repo string
	Base string
	// SHA is the commit that HEAD pointed at when the subagent started, with a clean tree.
	SHA  string
	Role WorkRole
	// Zones is the write zone of RoleQA: file paths, or directory prefixes that end in "/**".
	Zones    []string
	Baseline string
}

// CheckWork returns what is wrong with the work; an empty list means the run session may commit it.
func CheckWork(ctx context.Context, d WorkData) ([]string, error) {
	switch {
	case d.Role == RoleQA && len(d.Zones) == 0:
		return nil, errors.New("the qa role needs at least one zone")
	case d.Role != RoleQA && len(d.Zones) > 0:
		return nil, fmt.Errorf("the %s role takes no zone", d.Role)
	case d.Role == RoleQA && slices.ContainsFunc(d.Zones, func(z string) bool { return zoneAllows("", z) }):
		return nil, errors.New("a qa zone cannot cover the whole repo")
	}
	head, err := headSHA(ctx, d.Repo)
	if err != nil {
		return nil, err
	}
	var problems []string
	// only the run session commits, so a moved HEAD is itself a violation
	if head != d.SHA {
		problems = append(problems, fmt.Sprintf("HEAD moved (%s -> %s): a subagent must not commit", d.SHA, head))
	}
	var changed []string
	if d.Baseline != "" {
		changed, err = mergeWorkChanges(ctx, d)
	} else {
		mergePath, pathErr := gitOutput(ctx, d.Repo, "rev-parse", "--git-path", "MERGE_HEAD")
		if pathErr != nil {
			return nil, pathErr
		}
		path := strings.TrimSpace(mergePath)
		if !filepath.IsAbs(path) {
			path = filepath.Join(d.Repo, path)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			return nil, errors.New("active merge requires the parent's work merge handoff and a QA baseline")
		}
		changed, err = changedSince(ctx, d.Repo, d.SHA)
	}
	if err != nil {
		return nil, err
	}
	var forbidden []string
	switch d.Role {
	case RoleBuilder, RoleQA:
		qa, err := LoadQATestManifest(d.Base)
		if err != nil {
			return nil, err
		}
		wholeFiles := append(slices.Clone(qa.Files), qa.SupplementaryFiles...)
		allOwned := qa.AllOwnedFiles()
		for _, f := range changed {
			if d.Role == RoleBuilder {
				if slices.ContainsFunc(wholeFiles, func(q string) bool { return SameFile(q, f) }) {
					problems = append(problems, fmt.Sprintf("QA test file edited: %s", f))
					continue
				}
				if ownedTests := qa.TestsForFile(f); len(ownedTests) > 0 {
					problems = append(problems, builderPerTestProblems(ctx, d.Repo, d.SHA, f, ownedTests)...)
				}
				continue
			}
			if !slices.ContainsFunc(allOwned, func(q string) bool { return SameFile(q, f) }) {
				problems = append(problems, fmt.Sprintf("QA file is not listed in run/qa-tests.json: %s", f))
				continue
			}
			if len(qa.TestsForFile(f)) > 0 {
				if _, statErr := os.Stat(filepath.Join(d.Repo, filepath.FromSlash(f))); errors.Is(statErr, os.ErrNotExist) {
					problems = append(problems, fmt.Sprintf("cannot read QA test file %s: %v", f, statErr))
				}
			}
		}
		if d.Role == RoleQA {
			problems = append(problems, ValidateQATestsExist(d.Repo, qa)...)
			forbidden = OutsideZones(changed, d.Zones)
		}
	case RoleReader:
		forbidden = changed
	default:
		return nil, fmt.Errorf("unknown role %q", d.Role)
	}
	for _, f := range forbidden {
		problems = append(problems, fmt.Sprintf("file changed outside the write zone: %s", f))
	}
	return problems, nil
}

func builderPerTestProblems(ctx context.Context, repo, sha, file string, ownedTests []QATest) []string {
	var problems []string
	baseBody, baseErr := gitOutput(ctx, repo, "show", fmt.Sprintf("%s:%s", sha, file))
	curBytes, curErr := os.ReadFile(filepath.Join(repo, filepath.FromSlash(file)))
	curBody := string(curBytes)
	for _, qt := range ownedTests {
		if baseErr != nil || curErr != nil {
			problems = append(problems, fmt.Sprintf("QA test edited: %s in %s", qt.Name, file))
			continue
		}
		before, errBefore := ExtractTest(file, baseBody, qt.Name)
		after, errAfter := ExtractTest(file, curBody, qt.Name)
		if errBefore != nil || errAfter != nil || before != after {
			problems = append(problems, fmt.Sprintf("QA test edited: %s in %s", qt.Name, file))
		}
	}
	if baseErr == nil && curErr == nil {
		beforeEnv, errBefore := FileEnvelope(file, baseBody)
		afterEnv, errAfter := FileEnvelope(file, curBody)
		if errBefore != nil || errAfter != nil || beforeEnv != afterEnv {
			problems = append(problems, fmt.Sprintf("QA shared test file envelope edited: %s", file))
		}
	}
	return problems
}
