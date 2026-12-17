package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
)

type ManualPolicyData struct {
	IssueKey domain.IssueKey
	Repo string
	Checkout string
	RunBase string
	SHA string
	Reason string
	Previous domain.RedBase
	Scope *domain.ManualScopeCorrection
	Overrides map[string]string
}

func (g *Gate) ManualPolicy(ctx context.Context, d ManualPolicyData) (domain.ManualPolicyChange, error) {
	if strings.TrimSpace(d.Reason) == "" {
		return domain.ManualPolicyChange{}, fmt.Errorf("%w: manual policy refresh requires an explicit owner-action reason", ErrRefused)
	}
	if d.Scope != nil { return g.manualScope(ctx, d) }
	if !d.Previous.ManualOnly() || d.Previous.Repo != d.Repo {
		return domain.ManualPolicyChange{}, fmt.Errorf("%w: only an existing manual-only checkpoint of this repo may change policy", ErrRefused)
	}
	sha, err := refuseUnlessAt(ctx, d.Checkout, d.SHA)
	if err != nil {
		return domain.ManualPolicyChange{}, err
	}
	for _, ancestor := range []string{d.Previous.BaseSHA, d.Previous.TestsSHA} {
		if _, err := git(ctx, d.Checkout, "merge-base", "--is-ancestor", "--end-of-options", ancestor, sha); err != nil {
			return domain.ManualPolicyChange{}, fmt.Errorf("%w: the manual checkpoint must remain an ancestor of HEAD: %w", ErrRefused, err)
		}
	}
	criteriaBody, err := os.ReadFile(filepath.Join(engine.RunFolder(d.RunBase), criteriaFile))
	if err != nil {
		return domain.ManualPolicyChange{}, fmt.Errorf("cannot read the new manual policy: %w", err)
	}
	var criteria engine.Criteria
	if err := json.Unmarshal(criteriaBody, &criteria); err != nil {
		return domain.ManualPolicyChange{}, fmt.Errorf("cannot decode the new manual policy: %w", err)
	}
	qaBody, err := os.ReadFile(filepath.Join(engine.RunFolder(d.RunBase), "qa-tests.json"))
	if err != nil {
		return domain.ManualPolicyChange{}, fmt.Errorf("cannot read manual policy QA ownership: %w", err)
	}
	var qa engine.QATests
	if err := json.Unmarshal(qaBody, &qa); err != nil {
		return domain.ManualPolicyChange{}, fmt.Errorf("cannot decode manual policy QA ownership: %w", err)
	}
	if !manualCriteriaOnly(criteria, qa) {
		return domain.ManualPolicyChange{}, fmt.Errorf("%w: current policy must be entirely manual with empty QA ownership lists", ErrRefused)
	}
	if problems := engine.ValidateCriteria(criteria, ""); len(problems) > 0 {
		return domain.ManualPolicyChange{}, fmt.Errorf("%w: invalid manual criteria: %s", ErrRefused, strings.Join(problems, "; "))
	}
	if len(criteria.Criteria) != len(d.Previous.CriteriaTests) {
		return domain.ManualPolicyChange{}, fmt.Errorf("%w: manual policy refresh keeps the exact criterion identities", ErrRefused)
	}
	current := map[string]domain.CriterionTest{}
	var claims []domain.CriterionTest
	for _, criterion := range criteria.Criteria {
		claim := manualRequirement(criterion)
		current[criterion.ID] = claim
		claims = append(claims, claim)
	}
	seen := map[string]bool{}
	for _, old := range d.Previous.CriteriaTests {
		claim, ok := current[old.CriterionID]
		if !ok || seen[old.CriterionID] || old.HasInputs && !claim.HasInputs {
			return domain.ManualPolicyChange{}, fmt.Errorf("%w: criterion %s is missing or its input obligation is downgraded", ErrRefused, old.CriterionID)
		}
		seen[old.CriterionID] = true
		for kind, checks := range old.ManualCases {
			if len(claim.ManualCases[kind]) < len(checks) {
				return domain.ManualPolicyChange{}, fmt.Errorf("%w: criterion %s loses %s case coverage", ErrRefused, old.CriterionID, kind)
			}
		}
	}
	next := d.Previous
	next.TestsSHA = sha
	next.CriteriaTests = claims
	return domain.ManualPolicyChange{IssueKey: d.IssueKey, Repo: d.Repo, SHA: sha, Checkout: d.Checkout, RunBase: d.RunBase, Reason: d.Reason,
		Previous: d.Previous, Next: next, Criteria: criteriaBody, QA: qaBody}, nil
}
