package gate

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

const criteriaFile = "criteria.json"

// loadRunTests reads run/criteria.json and run/qa-tests.json; both must exist.
func loadRunTests(base string) (engine.Criteria, engine.QATests, error) {
	criteria, err := engine.LoadCriteria(filepath.Join(engine.RunFolder(base), criteriaFile))
	if err != nil {
		return engine.Criteria{}, engine.QATests{}, err
	}
	qaFiles, err := engine.LoadQATestManifest(base)
	if err != nil {
		return engine.Criteria{}, engine.QATests{}, err
	}
	return criteria, qaFiles, nil
}

// manualChecks lists what a human must check at the PR, one line per manual criterion.
func manualChecks(criteria engine.Criteria) []string {
	var manual []string
	for _, cr := range criteria.Criteria {
		if cr.Manual != "" {
			line := fmt.Sprintf("%s: %s", cr.ID, cr.Manual)
			for _, check := range cr.ManualCases {
				line = fmt.Sprintf("%s; %s: %s", line, check.Kind, check.Check)
			}
			manual = append(manual, line)
		}
	}
	return manual
}

// criteriaCheck is check (c): the criteria table is valid and QA-owned, and every criterion test whose file is in
// this repo passed on the head. A test whose file is in no repo of the run fails, so no test escapes every gate.
// It also returns the manual checks.
func (r *gateRun) criteriaCheck(ctx context.Context, language profile.Language, results junitResults) (domain.CheckResult, []string) {
	check := domain.CheckResult{Name: CheckCriteria, Status: domain.CheckFail}
	criteria, qaFiles, err := loadRunTests(r.d.RunBase)
	if err != nil {
		check.Detail = err.Error()
		return check, nil
	}
	manual := manualChecks(criteria)
	problems := append(engine.ValidateCriteria(criteria, language), engine.QAOwnershipProblems(criteria, qaFiles)...)
	problems = append(problems, frozenTestProblems(criteria, r.d.Red.CriteriaTests)...)
	problems = append(problems, r.retainedHeadProblems(ctx)...)
	here, err := trackedFiles(ctx, r.d.Checkout, r.sha)
	if err != nil {
		return stepResult(ctx, CheckCriteria, err), manual
	}
	var elsewhere []string
	for _, other := range r.d.OtherCheckouts {
		files, err := trackedFiles(ctx, other, "HEAD")
		if err != nil {
			return stepResult(ctx, CheckCriteria, err), manual
		}
		elsewhere = append(elsewhere, files...)
	}
	checked := 0
	if r.d.Red.TestsSHA != "" {
		_, _, current := redTests(criteria, qaFiles, here)
		for _, t := range current {
			if t.Requirement != "" && !slices.ContainsFunc(r.d.Red.CriteriaTests, func(old domain.CriterionTest) bool { return old.Requirement == t.Requirement && old.CriterionID == t.CriterionID }) {
				problems = append(problems, fmt.Sprintf("required %s criterion %s has no stored proof checkpoint", t.Requirement, t.CriterionID))
			}
			if t.Requirement == "manual" && slices.ContainsFunc(r.d.Red.CriteriaTests, func(old domain.CriterionTest) bool {
				return old.Requirement == "manual" && old.CriterionID == t.CriterionID && (old.Manual != "" || len(old.ManualCases) > 0) && !keepsRequirement(t, []domain.CriterionTest{old})
			}) {
				problems = append(problems, fmt.Sprintf("manual criterion %s changed its obligations; refresh the proof checkpoint", t.CriterionID))
			}
			if t.Requirement == "" && !slices.ContainsFunc(r.d.Red.CriteriaTests, func(old domain.CriterionTest) bool { return sameCriterionTest(t, old) }) {
				problems = append(problems, fmt.Sprintf("criterion test %s (%s) has no stored %s proof; run red in QA", t.ID, t.JUnitName, t.Proof))
			}
		}
	}
	for _, cr := range criteria.Criteria {
		if cr.Pending != "" {
			problems = append(problems, fmt.Sprintf("%s: required integration pending: %s", cr.ID, cr.Pending))
		}
		for _, t := range cr.Tests {
			if _, ok := trackedPath(here, t.File); !ok {
				if _, ok := trackedPath(elsewhere, t.File); !ok {
					problems = append(problems, fmt.Sprintf("%s: test %s file %s is in no repo of the run", cr.ID, t.ID, t.File))
				}
				continue
			}
			checked++
			o, ok := results.outcomeOf(t.JUnitName)
			switch {
			case !ok:
				problems = append(problems, fmt.Sprintf("%s: test %s %s is missing from the JUnit report", cr.ID, t.ID, t.JUnitName))
			case o != outcomePassed:
				problems = append(problems, fmt.Sprintf("%s: test %s %s %s", cr.ID, t.ID, t.JUnitName, o))
			}
		}
	}
	if len(problems) > 0 {
		check.Detail = strings.Join(problems, "; ")
		return check, manual
	}
	check.Status = domain.CheckPass
	check.Detail = fmt.Sprintf("%d criterion tests in this repo passed", checked)
	return check, manual
}

// frozenTestProblems lists the criterion tests of the red proof that run/criteria.json dropped or swapped.
func frozenTestProblems(criteria engine.Criteria, frozen []domain.CriterionTest) []string {
	var problems []string
	for _, old := range frozen {
		if old.Requirement == "fixture-migration" && old.Fixture != nil {
			continue
		}
		if old.Requirement != "" {
			found := false
			for _, cr := range criteria.Criteria {
				if cr.ID != old.CriterionID {
					continue
				}
				found = (!old.HasInputs || cr.HasInputs) &&
					(old.Requirement == "manual" && cr.Manual != "" && len(cr.ManualCases) > 0 && cr.Pending == "" || old.Requirement == "pending" && cr.Pending != "")
				if found && old.Requirement == "manual" {
					found = keepsRequirement(old, []domain.CriterionTest{manualRequirement(cr)})
				}
			}
			if !found {
				problems = append(problems, fmt.Sprintf("required %s criterion %s is missing or needs red re-proof after integration", old.Requirement, old.CriterionID))
			}
			continue
		}
		kept := false
		for _, cr := range criteria.Criteria {
			for _, t := range cr.Tests {
				kept = kept || sameCriterionTest(domain.CriterionTest{ID: t.ID, JUnitName: t.JUnitName, File: t.File, OwnedTest: old.OwnedTest, Proof: t.Proof, CriterionID: cr.ID, HasInputs: cr.HasInputs}, old)
			}
		}
		if !kept {
			problems = append(problems, fmt.Sprintf("criterion test %s (%s in %s) of the red proof is dropped or changed in run/criteria.json", old.ID, old.JUnitName, old.File))
		}
	}
	return problems
}
