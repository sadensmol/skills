package gate

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
)

func extendedEvidence(c engine.Criteria) bool {
	return slices.ContainsFunc(c.Criteria, func(cr engine.Criterion) bool {
		return cr.Pending != "" || len(cr.ManualCases) > 0 || slices.ContainsFunc(cr.Tests, func(t engine.TestRef) bool { return t.Proof != "" })
	})
}

func hasExtendedProof(tests []domain.CriterionTest) bool {
	return slices.ContainsFunc(tests, func(t domain.CriterionTest) bool { return t.Proof != "" || t.Requirement != "" })
}

func keepsRequirement(old domain.CriterionTest, current []domain.CriterionTest) bool {
	return slices.ContainsFunc(current, func(t domain.CriterionTest) bool {
		if t.CriterionID != old.CriterionID || old.HasInputs && !t.HasInputs {
			return false
		}
		if old.Manual != "" && t.Manual != old.Manual {
			return false
		}
		for kind, checks := range old.ManualCases {
			for _, check := range checks {
				if !slices.Contains(t.ManualCases[kind], check) {
					return false
				}
			}
		}
		if t.Requirement == old.Requirement {
			return true
		}
		return old.Requirement == "pending" && t.Requirement == "" && t.Proof != "retained"
	})
}

func manualRequirement(cr engine.Criterion) domain.CriterionTest {
	cases := map[string][]string{}
	for _, check := range cr.ManualCases {
		kind := string(check.Kind)
		cases[kind] = append(cases[kind], check.Check)
	}
	return domain.CriterionTest{CriterionID: cr.ID, Requirement: "manual", HasInputs: cr.HasInputs, Manual: cr.Manual, ManualCases: cases}
}

func manualCriteriaOnly(c engine.Criteria, qa engine.QATests) bool {
	if len(c.Criteria) == 0 || len(qa.Files) != 0 || len(qa.SupplementaryFiles) != 0 || len(qa.Tests) != 0 || len(qa.SupplementaryTests) != 0 {
		return false
	}
	for _, cr := range c.Criteria {
		if len(cr.Tests) != 0 || cr.Pending != "" || strings.TrimSpace(cr.Manual) == "" || len(cr.ManualCases) == 0 {
			return false
		}
	}
	return true
}

// withoutMergeImports drops the supplementary ownership that an authenticated work-merge receipt imported from a
// merged commit the head contains: it is the merged base's proven evidence, not new automated evidence of the run.
func withoutMergeImports(ctx context.Context, base, checkout, sha string, qa engine.QATests) (engine.QATests, error) {
	imports, err := engine.MergeImports(ctx, base, checkout)
	if err != nil {
		return qa, fmt.Errorf("cannot read merge-imported QA ownership: %w", err)
	}
	for _, in := range imports {
		if _, err := git(ctx, checkout, "merge-base", "--is-ancestor", "--end-of-options", in.Incoming, sha); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				continue
			}
			return qa, fmt.Errorf("cannot check the merged commit %s: %w", in.Incoming, err)
		}
		qa.SupplementaryFiles = slices.DeleteFunc(slices.Clone(qa.SupplementaryFiles), func(f string) bool {
			return slices.ContainsFunc(in.Files, func(i string) bool { return engine.SameFile(i, f) })
		})
		qa.SupplementaryTests = slices.DeleteFunc(slices.Clone(qa.SupplementaryTests), func(t engine.QATest) bool {
			return slices.ContainsFunc(in.Tests, func(i engine.QATest) bool { return engine.SameQATest(i, t) })
		})
	}
	return qa, nil
}

type retainedData struct {
	checkout string
	sha string
	parent string
	previousBase string
	previous []domain.CriterionTest
	tests []domain.CriterionTest
	overrides map[string]string
	out string
}

// proveRetained verifies every retained test on its untouched baseline; it returns the profile that the baseline runs detected.
func (g *Gate) proveRetained(ctx context.Context, trees *scratch, d retainedData) (Detected, error) {
	var det Detected
	groups := map[string][]domain.CriterionTest{}
	var bases []string
	for i := range d.tests {
		t := &d.tests[i]
		if t.Proof != "retained" || t.Requirement != "" {
			continue
		}
		t.BaselineSHA = d.parent
		for _, old := range d.previous {
			if old.Proof == "retained" && sameCriterionTest(*t, old) && d.parent == d.previousBase {
				t.BaselineSHA = old.BaselineSHA
				break
			}
		}
		if t.BaselineSHA == "" {
			return Detected{}, fmt.Errorf("%w: retained test %s has no stored baseline", ErrRefused, t.ID)
		}
		if _, err := redBase(ctx, d.checkout, d.sha, t.BaselineSHA); err != nil {
			return Detected{}, err
		}
		tracked, err := trackedFiles(ctx, d.checkout, t.BaselineSHA)
		if err != nil {
			return Detected{}, err
		}
		if _, ok := trackedPath(tracked, t.File); !ok {
			return Detected{}, fmt.Errorf("%w: retained test file %s does not exist on baseline %s", ErrRefused, t.File, t.BaselineSHA)
		}
		if t.OwnedTest != "" {
			if err := verifyOwnedTestUnchanged(ctx, d.checkout, t.BaselineSHA, d.sha, t.File, t.OwnedTest); err != nil {
				return Detected{}, fmt.Errorf("%w: retained test %s in %s must remain unchanged from baseline %s: %v; changed behavior needs red proof", ErrRefused, t.OwnedTest, t.File, t.BaselineSHA, err)
			}
		} else {
			changed, err := changedQAFiles(ctx, d.checkout, t.BaselineSHA, d.sha, []string{t.File})
			if err != nil {
				return Detected{}, err
			}
			if len(changed) > 0 {
				return Detected{}, fmt.Errorf("%w: retained test file %s must remain unchanged from baseline %s; changed behavior needs red proof", ErrRefused, t.File, t.BaselineSHA)
			}
		}
		if _, seen := groups[t.BaselineSHA]; !seen {
			bases = append(bases, t.BaselineSHA)
		}
		groups[t.BaselineSHA] = append(groups[t.BaselineSHA], *t)
	}
	for i, base := range bases {
		name := fmt.Sprintf("retained-%d", i)
		dir, err := trees.add(ctx, name, base)
		if err != nil {
			return Detected{}, err
		}
		var files []string
		for _, t := range groups[base] {
			files = append(files, t.File)
		}
		dirs, err := testDirs(dir, filepath.Join(d.out, name), d.overrides, files)
		if err != nil {
			return Detected{}, err
		}
		baseDet, _, results, err := g.testRun(ctx, dirs, d.overrides)
		if err != nil {
			return Detected{}, err
		}
		for _, t := range groups[base] {
			outcome, ok := results.outcomeOf(t.JUnitName)
			if !ok || outcome != outcomePassed {
				return Detected{}, fmt.Errorf("%w: retained test %s (%s) is not passing in the untouched baseline %s (outcome %s, present %t)", ErrRefused, t.ID, t.JUnitName, base, outcome, ok)
			}
		}
		det = baseDet
	}
	return det, nil
}

func (r *gateRun) retainedHeadProblems(ctx context.Context) []string {
	var problems []string
	for _, t := range r.d.Red.CriteriaTests {
		if t.Proof != "retained" || t.Requirement != "" {
			continue
		}
		if t.BaselineSHA == "" {
			problems = append(problems, fmt.Sprintf("retained test %s has no verified baseline", t.ID))
			continue
		}
		if t.OwnedTest != "" {
			if err := verifyOwnedTestUnchanged(ctx, r.d.Checkout, t.BaselineSHA, r.sha, t.File, t.OwnedTest); err != nil {
				problems = append(problems, fmt.Sprintf("retained QA test %s in %s changed from verified baseline %s: %v; prove a promotion to red instead", t.OwnedTest, t.File, t.BaselineSHA, err))
			}
			continue
		}
		changed, err := changedQAFiles(ctx, r.d.Checkout, t.BaselineSHA, r.sha, []string{t.File})
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if len(changed) > 0 {
			problems = append(problems, fmt.Sprintf("retained QA file %s changed from verified baseline %s; prove a promotion to red instead", t.File, t.BaselineSHA))
		}
	}
	return problems
}
