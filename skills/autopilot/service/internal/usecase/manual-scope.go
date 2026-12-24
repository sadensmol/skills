package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/repository"
)

const scopeAuditMarker = "owner-source scope correction; audit receipt "

func (g *Gate) RequireCurrentGate(ctx context.Context, key domain.IssueKey, repo, sha string) error {
	if err := g.RequireFixture(ctx, key, repo, sha); err != nil { return err }
	t, err := g.target(ctx, key, repo)
	if err != nil { return err }
	repos, err := g.d.Runs.Repos(ctx, key)
	if err != nil { return fmt.Errorf("cannot bind publication proof: %w", err) }
	for _, current := range repos {
		if current.Repo == repo && current.Migration != nil { return g.requireMigrationPublication(ctx, t, *current.Migration, sha) }
		if current.Repo != repo || current.Fixture != nil || current.RedTestsSHA == "" { continue }
		verdict, err := g.d.Verdicts.Latest(ctx, key, repo)
		if err != nil { return fmt.Errorf("cannot read the current publication gate: %w", err) }
		if verdict.SHA != sha || !verdict.Passed() { return fmt.Errorf("%w: publication needs actual gate PASS at current HEAD", gate.ErrRefused) }
		return g.d.Checker.RequirePolicyMetadata(ctx, gate.RunData{
			Checkout: t.checkout, SHA: sha, RunBase: t.run.WorktreeBase, Overrides: t.repo.ProfileOverrides, Red: redProof(current),
		}, verdict)
	}
	return nil
}

func (g *Gate) scopeGateSeal(ctx context.Context, t gateTarget, proof domain.RedBase) (string, error) {
	protected := false
	for _, entry := range proof.ReProofs { protected = protected || strings.HasPrefix(entry, scopeAuditMarker) }
	if !protected { return "", nil }
	criteria, err := os.ReadFile(filepath.Join(engine.RunFolder(t.run.WorktreeBase), "criteria.json"))
	if err != nil { return "", fmt.Errorf("cannot bind corrected gate criteria: %w", err) }
	qa, err := os.ReadFile(filepath.Join(engine.RunFolder(t.run.WorktreeBase), "qa-tests.json"))
	if err != nil { return "", fmt.Errorf("cannot bind corrected gate ownership: %w", err) }
	repos, err := g.d.Runs.Repos(ctx, t.run.IssueKey)
	if err != nil { return "", fmt.Errorf("cannot recheck corrected gate proof: %w", err) }
	for _, current := range repos {
		if current.Repo == proof.Repo && !reflect.DeepEqual(redProof(current), proof) { return "", fmt.Errorf("%w: corrected proof changed during the gate", gate.ErrRefused) }
	}
	body, err := json.Marshal(struct { Criteria string; QA string; Proof domain.RedBase }{Criteria: string(criteria), QA: string(qa), Proof: proof})
	if err != nil { return "", fmt.Errorf("cannot seal corrected gate inputs: %w", err) }
	return fmt.Sprintf("%x", sha256.Sum256(body)), nil
}

func (g *Gate) refreshManualScope(ctx context.Context, d ManualPolicyRefreshData) (ManualPolicyRefreshResult, error) {
	if d.OwnerAsk <= 0 || d.QAProposal == "" || d.Corrections == "" || strings.TrimSpace(d.Reason) == "" || g.d.OwnerAsks == nil || g.d.Guard == nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("%w: mixed scope correction needs native owner source, QA proposal, exact edits and guarded control-room adjudication", gate.ErrRefused)
	}
	release, err := g.claim(d.Key, d.Repo)
	if err != nil { return ManualPolicyRefreshResult{}, err }
	defer release()
	defer g.d.Guard.LockRun(d.Key)()
	t, err := g.target(ctx, d.Key, d.Repo)
	if err != nil { return ManualPolicyRefreshResult{}, err }
	store := repository.NewManualPolicy(filepath.Join(engine.RunFolder(t.run.WorktreeBase), "manual-policy-audit"))
	before := ""
	if d.Receipt != "" {
		audit, err := store.Load(d.Receipt)
		if err != nil { return ManualPolicyRefreshResult{}, err }
		if audit.Change.Scope == nil { return ManualPolicyRefreshResult{}, fmt.Errorf("%w: receipt is not a source-bound scope correction", gate.ErrRefused) }
		before = audit.Change.Scope.BeforeCriteria
	}
	change, err := g.scopeChange(ctx, t, d, before)
	if err != nil { return ManualPolicyRefreshResult{}, err }
	body, err := json.Marshal(change)
	if err != nil { return ManualPolicyRefreshResult{}, fmt.Errorf("cannot bind scope preview: %w", err) }
	receipt := fmt.Sprintf("%x", sha256.Sum256(body))
	if d.Receipt != "" && d.Receipt != receipt { return ManualPolicyRefreshResult{}, fmt.Errorf("%w: stale source-bound scope receipt", gate.ErrRefused) }
	checkpoint := change.Next
	checkpoint.ReProofs = append(append([]string(nil), checkpoint.ReProofs...), fmt.Sprintf("%s%s; obligation text only; original automated proof retained; fresh gate required", scopeAuditMarker, receipt))
	audit := domain.ManualPolicyAudit{Change: change, Receipt: receipt, Checkpoint: checkpoint, CreatedAt: g.d.Now()}
	path, err := store.Save(audit)
	if err != nil { return ManualPolicyRefreshResult{}, fmt.Errorf("cannot archive source-bound scope preview: %w", err) }
	result := ManualPolicyRefreshResult{Receipt: receipt, Audit: path, BeforeHash: change.Scope.BeforeHash, AfterHash: change.Scope.AfterHash, Criteria: change.Scope.AfterCriteria}
	if d.Receipt == "" { return result, nil }
	current, err := g.target(ctx, d.Key, d.Repo)
	if err != nil { return ManualPolicyRefreshResult{}, err }
	checked, err := g.scopeChange(ctx, current, d, before)
	if err != nil { return ManualPolicyRefreshResult{}, fmt.Errorf("scope changed while archiving: %w", err) }
	checkedBody, err := json.Marshal(checked)
	if err != nil { return ManualPolicyRefreshResult{}, fmt.Errorf("cannot rebind scope proof: %w", err) }
	if fmt.Sprintf("%x", sha256.Sum256(checkedBody)) != receipt { return ManualPolicyRefreshResult{}, fmt.Errorf("%w: scope evidence changed before storage", gate.ErrRefused) }
	if err := ctx.Err(); err != nil { return ManualPolicyRefreshResult{}, fmt.Errorf("scope correction stopped before storage: %w", err) }
	writer, ok := g.d.Runs.(interface { ApplyManualPolicy(context.Context, repository.ApplyManualPolicyData) error })
	if !ok { return ManualPolicyRefreshResult{}, fmt.Errorf("%w: atomic scope proof storage is unavailable", gate.ErrRefused) }
	if err := writer.ApplyManualPolicy(ctx, repository.ApplyManualPolicyData{Run: current.run, Previous: change.Previous, Next: checkpoint, Now: g.d.Now()}); err != nil {
		return ManualPolicyRefreshResult{}, fmt.Errorf("cannot store source-bound scope correction: %w", err)
	}
	result.Applied = true
	return result, nil
}

func (g *Gate) scopeChange(ctx context.Context, t gateTarget, d ManualPolicyRefreshData, before string) (domain.ManualPolicyChange, error) {
	ask, err := g.d.OwnerAsks.Find(ctx, d.OwnerAsk)
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot read native scope source: %w", err) }
	if ask.IssueKey != d.Key || ask.Status != domain.AskAnswered || strings.TrimSpace(ask.Answer) == "" || strings.TrimSpace(ask.Question) == "" ||
		ask.CreatedAt.IsZero() || ask.ClosedAt.IsZero() || ask.ClosedAt.Before(ask.CreatedAt) ||
		(ask.AnsweredBy != domain.AnsweredBySlack && ask.AnsweredBy != domain.AnsweredByAgterm) || t.run.ChannelID == "" || t.run.ThreadTS == "" {
		return domain.ManualPolicyChange{}, fmt.Errorf("%w: scope source must be an answered native ask in this run's immutable issue/thread", gate.ErrRefused)
	}
	proposal, err := scopeFile(t.run.WorktreeBase, d.QAProposal)
	if err != nil { return domain.ManualPolicyChange{}, err }
	corrections, err := scopeFile(t.run.WorktreeBase, d.Corrections)
	if err != nil { return domain.ManualPolicyChange{}, err }
	issue, err := scopeFile(t.run.WorktreeBase, "run/issue.md")
	if err != nil { return domain.ManualPolicyChange{}, err }
	if len(strings.TrimSpace(string(proposal))) == 0 { return domain.ManualPolicyChange{}, fmt.Errorf("%w: full QA proposal is empty", gate.ErrRefused) }
	repos, err := g.d.Runs.Repos(ctx, d.Key)
	if err != nil { return domain.ManualPolicyChange{}, fmt.Errorf("cannot read scope proof: %w", err) }
	var previous domain.RedBase
	for _, repo := range repos {
		if repo.Repo == d.Repo {
			if repo.Fixture != nil || repo.Migration != nil { return domain.ManualPolicyChange{}, fmt.Errorf("%w: selected evidence generations cannot use ordinary scope correction", gate.ErrRefused) }
			previous = redProof(repo)
		}
	}
	scope := &domain.ManualScopeCorrection{Purpose: "source-provenance correction; no policy outcome selected", Ask: ask, ChannelID: t.run.ChannelID, ThreadTS: t.run.ThreadTS, ProposalPath: d.QAProposal,
		Proposal: string(proposal), CorrectionsPath: d.Corrections, Corrections: string(corrections), Issue: string(issue), BeforeCriteria: before}
	return g.d.Checker.ManualPolicy(ctx, gate.ManualPolicyData{IssueKey: d.Key, Repo: d.Repo, Checkout: t.checkout, RunBase: t.run.WorktreeBase,
		SHA: d.SHA, Reason: d.Reason, Previous: previous, Scope: scope, Overrides: t.repo.ProfileOverrides})
}

func scopeFile(base, name string) ([]byte, error) {
	if filepath.IsAbs(name) || filepath.Clean(name) != name || !strings.HasPrefix(name, "run/") { return nil, fmt.Errorf("%w: scope evidence must be a run-relative file", gate.ErrRefused) }
	root, err := filepath.EvalSymlinks(base)
	if err != nil { return nil, fmt.Errorf("cannot resolve scope run base: %w", err) }
	path, err := filepath.EvalSymlinks(filepath.Join(base, name))
	if err != nil { return nil, fmt.Errorf("cannot resolve scope evidence: %w", err) }
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, fmt.Sprintf("..%c", filepath.Separator)) { return nil, fmt.Errorf("%w: scope evidence leaves the run", gate.ErrRefused) }
	body, err := os.ReadFile(path)
	if err != nil { return nil, fmt.Errorf("cannot read scope evidence: %w", err) }
	return body, nil
}
