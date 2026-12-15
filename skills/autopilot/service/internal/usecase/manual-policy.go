package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/repository"
)

type ManualPolicyRefreshData struct {
	Key domain.IssueKey
	Repo string
	SHA string
	Reason string
	Receipt string
	OwnerAsk domain.AskID
	QAProposal string
	Corrections string
}

type ManualPolicyRefreshResult struct {
	Receipt string `json:"receipt"`
	Applied bool `json:"applied"`
	Audit string `json:"audit,omitempty"`
	BeforeHash string `json:"before_hash,omitempty"`
	AfterHash string `json:"after_hash,omitempty"`
	Criteria string `json:"criteria,omitempty"`
}

func (g *Gate) RefreshManualPolicy(ctx context.Context, d ManualPolicyRefreshData) (ManualPolicyRefreshResult, error) {
	if d.OwnerAsk != 0 || d.QAProposal != "" || d.Corrections != "" { return g.refreshManualScope(ctx, d) }
	t, err := g.target(ctx, d.Key, d.Repo)
	if err != nil {
		return ManualPolicyRefreshResult{}, err
	}
	release, err := g.claim(d.Key, d.Repo)
	if err != nil {
		return ManualPolicyRefreshResult{}, err
	}
	defer release()
	repos, err := g.d.Runs.Repos(ctx, d.Key)
	if err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("cannot load the previous manual checkpoint: %w", err)
	}
	var previous domain.RedBase
	for _, repo := range repos {
		if repo.Repo == d.Repo {
			previous = redProof(repo)
		}
	}
	data := gate.ManualPolicyData{IssueKey: d.Key, Repo: d.Repo, Checkout: t.checkout, RunBase: t.run.WorktreeBase,
		SHA: d.SHA, Reason: d.Reason, Previous: previous}
	change, err := g.d.Checker.ManualPolicy(ctx, data)
	if err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("cannot refresh manual policy: %w", err)
	}
	body, err := json.Marshal(change)
	if err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("cannot bind the manual policy receipt: %w", err)
	}
	receipt := fmt.Sprintf("%x", sha256.Sum256(body))
	result := ManualPolicyRefreshResult{Receipt: receipt}
	if d.Receipt == "" {
		return result, nil
	}
	if d.Receipt != receipt {
		return ManualPolicyRefreshResult{}, fmt.Errorf("%w: stale manual policy receipt; run, repo, HEAD, reason, checkpoint or criteria changed", gate.ErrRefused)
	}
	dir := filepath.Join(engine.RunFolder(t.run.WorktreeBase), "manual-policy-audit")
	checkpoint := change.Next
	checkpoint.ReProofs = append(append([]string(nil), checkpoint.ReProofs...), fmt.Sprintf("%s: owner-action manual-only policy refresh at %s; audit receipt %s; no automated red proof", d.Repo, change.SHA, receipt))
	audit := domain.ManualPolicyAudit{Change: change, Receipt: receipt, Checkpoint: checkpoint, CreatedAt: g.d.Now()}
	path, err := repository.NewManualPolicy(dir).Save(audit)
	if err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("manual checkpoint was not changed because its audit could not be archived: %w", err)
	}
	current, err := g.target(ctx, d.Key, d.Repo)
	if err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("manual policy run changed while archiving: %w", err)
	}
	data.Checkout, data.RunBase = current.checkout, current.run.WorktreeBase
	currentRepos, err := g.d.Runs.Repos(ctx, d.Key)
	if err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("cannot recheck the stored manual checkpoint: %w", err)
	}
	data.Previous = domain.RedBase{}
	for _, repo := range currentRepos {
		if repo.Repo == d.Repo {
			data.Previous = redProof(repo)
		}
	}
	checked, err := g.d.Checker.ManualPolicy(ctx, data)
	if err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("manual policy changed while archiving its audit: %w", err)
	}
	checkedBody, err := json.Marshal(checked)
	if err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("cannot recheck the manual policy receipt: %w", err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(checkedBody)) != receipt {
		return ManualPolicyRefreshResult{}, fmt.Errorf("%w: manual policy receipt changed before checkpoint storage", gate.ErrRefused)
	}
	if err := g.d.Runs.SetRedBase(ctx, d.Key, checkpoint, g.d.Now()); err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("cannot store the audited manual checkpoint: %w", err)
	}
	result.Applied, result.Audit = true, path
	return result, nil
}
