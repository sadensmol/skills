package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/transcript"
)

func (g *Gate) migrationProposal(ctx context.Context, t gateTarget, generation domain.ProofMigrationGeneration) (domain.ProofMigrationProposal, error) {
	var proposal domain.ProofMigrationProposal
	name := fmt.Sprintf("proposal-%s.json", generation.ProposalHash)
	if !migrationHashPattern.MatchString(generation.ProposalHash) || generation.Reports[name] != generation.ProposalHash {
		return proposal, fmt.Errorf("%w: missing selected migration proposal", gate.ErrRefused)
	}
	body, err := os.ReadFile(filepath.Join(migrationFolder(t.run, t.repo.Name, generation.ID), name))
	if err != nil { return proposal, fmt.Errorf("cannot read selected migration view: %w", err) }
	if fmt.Sprintf("%x", sha256.Sum256(body)) != generation.ProposalHash { return proposal, fmt.Errorf("%w: selected migration view changed", gate.ErrRefused) }
	if err := json.Unmarshal(body, &proposal); err != nil { return proposal, fmt.Errorf("cannot decode selected migration view: %w", err) }
	if proposal.Version != 1 || proposal.Generation != generation.ID || proposal.SHA != generation.Proof.TestsSHA {
		return proposal, fmt.Errorf("%w: selected migration view belongs to another proof", gate.ErrRefused)
	}
	if err := engine.ProofMigrationCandidate(ctx, engine.ProofMigrationSourceData{Repo: t.checkout, Base: t.run.WorktreeBase, Receipt: generation.Binding.Receipt, Accepted: generation.Proof.TestsSHA}, proposal); err != nil {
		return proposal, fmt.Errorf("%w: selected candidate changed: %w", gate.ErrRefused, err)
	}
	return proposal, nil
}

func (g *Gate) migrationGate(ctx context.Context, t gateTarget, generation domain.ProofMigrationGeneration, sha string) (domain.Verdict, error) {
	if (generation.Stage != "accepted" && generation.Stage != "gated") ||
		t.run.Phase != qaPhase || !domain.QAStepActive(ctx, t.run.IssueKey) {
		return domain.Verdict{}, fmt.Errorf("%w: migration gate requires accepted exact-HEAD proof and tracked QA admission", gate.ErrRefused)
	}
	if g.d.MigrationAudits == nil || g.d.Guard == nil || g.d.Checker == nil || g.d.Migrations == nil {
		return domain.Verdict{}, fmt.Errorf("%w: guarded native migration gate is unavailable", gate.ErrRefused)
	}
	if _, err := g.migrationHistory(ctx, t, generation); err != nil { return domain.Verdict{}, err }
	proposal, err := g.migrationProposal(ctx, t, generation)
	if err != nil { return domain.Verdict{}, err }
	data := transcript.ProofMigrationAuditsData{Run: t.run, Reports: []string{generation.Audits[0].Report, generation.Audits[1].Report},
		After: max(generation.FailureAudits[0].CompletedAt, generation.FailureAudits[1].CompletedAt), Kind: "carryover",
		BindingHash: generation.BindingHash, Generation: generation.ID, SHA: generation.Proof.TestsSHA, ProposalHash: generation.ProposalHash, Expected: generation.FailureAudits}
	audits, err := g.d.MigrationAudits(ctx, data)
	if err != nil { return domain.Verdict{}, fmt.Errorf("%w: current native migration audits: %w", gate.ErrRefused, err) }
	if !reflect.DeepEqual(audits, generation.Audits) { return domain.Verdict{}, fmt.Errorf("%w: accepted migration audit provenance changed", gate.ErrRefused) }
	folder := migrationFolder(t.run, t.repo.Name, generation.ID)
	attempt, err := os.MkdirTemp(folder, "gate-")
	if err != nil { return domain.Verdict{}, fmt.Errorf("cannot allocate migration gate attempt: %w", err) }
	result, gateErr := g.d.Checker.Run(ctx, gate.RunData{Checkout: t.checkout, SHA: sha, RunBase: t.run.WorktreeBase, DefaultBranch: t.repo.DefaultBranch,
		Overrides: t.repo.ProfileOverrides, ManualQA: t.repo.Test.Enabled(), Red: generation.Proof, OtherCheckouts: t.others,
		Out: filepath.Join(attempt, "checks"), Migration: &proposal})
	record := struct { Result gate.Result; Error string }{Result: result}
	if gateErr != nil { record.Error = gateErr.Error() }
	body, err := json.Marshal(record)
	if err != nil { return domain.Verdict{}, fmt.Errorf("cannot preserve migration gate attempt: %w", err) }
	if err := writeFixtureEvidence(filepath.Join(attempt, "result.json"), body); err != nil { return domain.Verdict{}, err }
	if gateErr != nil { return domain.Verdict{}, fmt.Errorf("migration gate failed to run; immutable attempt retained: %w", gateErr) }
	again, err := g.d.MigrationAudits(ctx, data)
	if err != nil { return domain.Verdict{}, fmt.Errorf("cannot recheck native migration audits: %w", err) }
	if !reflect.DeepEqual(audits, again) { return domain.Verdict{}, fmt.Errorf("%w: native audit changed during migration gate", gate.ErrRefused) }
	if g.d.Guard == nil { return domain.Verdict{}, fmt.Errorf("%w: migration run guard is unavailable", gate.ErrRefused) }
	defer g.d.Guard.LockRun(t.run.IssueKey)()
	current, err := g.target(ctx, t.run.IssueKey, t.repo.Name)
	if err != nil { return domain.Verdict{}, err }
	if !t.run.FixtureCompletionMatches(current.run, domain.QAStepActive(ctx, t.run.IssueKey)) { return domain.Verdict{}, fmt.Errorf("%w: migration run changed before gate storage", gate.ErrRefused) }
	if _, err := g.migrationHistory(ctx, current, generation); err != nil { return domain.Verdict{}, err }
	if _, err := g.migrationProposal(ctx, current, generation); err != nil { return domain.Verdict{}, err }
	if err := g.d.Checker.RequireMigrationHead(ctx, gate.RunData{Checkout: current.checkout, SHA: sha, RunBase: current.run.WorktreeBase,
		Overrides: current.repo.ProfileOverrides, Red: generation.Proof, Migration: &proposal}); err != nil { return domain.Verdict{}, err }
	now := g.d.Now()
	verdict := domain.Verdict{IssueKey: t.run.IssueKey, Repo: t.repo.Name, SHA: result.SHA, Checks: result.Checks,
		Manual: result.Manual, RedReProofs: generation.Proof.ReProofs, CreatedAt: now}
	entries, err := os.ReadDir(folder)
	if err != nil { return domain.Verdict{}, fmt.Errorf("cannot preserve migration attempt inventory: %w", err) }
	var attempts []string
	for _, entry := range entries {
		if entry.IsDir() { attempts = append(attempts, entry.Name()) }
	}
	inventory, err := json.Marshal(attempts)
	if err != nil { return domain.Verdict{}, fmt.Errorf("cannot encode migration attempt inventory: %w", err) }
	hash, err := migrationHash(verdict)
	if err != nil { return domain.Verdict{}, err }
	if err := writeFixtureEvidence(filepath.Join(folder, fmt.Sprintf("gate-selection-%s.json", hash)), inventory); err != nil { return domain.Verdict{}, err }
	generation.Reports = maps.Clone(generation.Reports)
	if err := migrationSealReports(folder, folder, generation.Reports); err != nil { return domain.Verdict{}, err }
	if err := g.d.Verdicts.Save(ctx, verdict, now); err != nil { return domain.Verdict{}, fmt.Errorf("cannot store migration gate verdict: %w", err) }
	generation.Stage, generation.Gate = "gated", verdict
	if _, err := g.d.Migrations.Append(ctx, repository.AppendProofMigrationData{Run: current.run, Repo: t.repo.Name, Expected: generation.Revision, Next: generation, Now: now}); err != nil {
		return domain.Verdict{}, fmt.Errorf("cannot append migration gate verdict: %w", err)
	}
	return verdict, nil
}

func (g *Gate) requireMigrationPublication(ctx context.Context, t gateTarget, generation domain.ProofMigrationGeneration, sha string) error {
	if generation.Stage != "reviewed" || generation.Outcome != "PASS" ||
		generation.Gate.SHA != sha || !generation.Gate.Passed() || g.d.Review == nil {
		return fmt.Errorf("%w: migration publication requires exact-HEAD acceptance, fresh gate and native full-review PASS", gate.ErrRefused)
	}
	if _, err := g.migrationHistory(ctx, t, generation); err != nil { return err }
	gateHash, err := migrationHash(generation.Gate)
	if err != nil { return err }
	folder := migrationFolder(t.run, t.repo.Name, generation.ID)
	inventoryName := fmt.Sprintf("gate-selection-%s.json", gateHash)
	if generation.Reports[inventoryName] == "" { return fmt.Errorf("%w: selected gate lacks its immutable attempt inventory", gate.ErrRefused) }
	body, err := os.ReadFile(filepath.Join(folder, inventoryName))
	if err != nil { return fmt.Errorf("cannot read selected migration attempt inventory: %w", err) }
	var recorded []string
	if err := json.Unmarshal(body, &recorded); err != nil { return fmt.Errorf("cannot decode selected migration attempt inventory: %w", err) }
	entries, err := os.ReadDir(folder)
	if err != nil { return fmt.Errorf("cannot inspect latest migration attempts: %w", err) }
	var attempts []string
	for _, entry := range entries {
		if entry.IsDir() { attempts = append(attempts, entry.Name()) }
	}
	if !reflect.DeepEqual(attempts, recorded) { return fmt.Errorf("%w: a later failed or unfinished attempt needs a fresh completed gate", gate.ErrRefused) }
	proposal, err := g.migrationProposal(ctx, t, generation)
	if err != nil { return err }
	if err := g.d.Checker.RequireMigrationHead(ctx, gate.RunData{Checkout: t.checkout, SHA: sha, RunBase: t.run.WorktreeBase,
		Overrides: t.repo.ProfileOverrides, Red: generation.Proof, Migration: &proposal}); err != nil { return err }
	verdict, err := g.d.Verdicts.Latest(ctx, t.run.IssueKey, t.repo.Name)
	if err != nil { return fmt.Errorf("cannot read publication migration gate: %w", err) }
	verdictHash, err := migrationHash(verdict)
	if err != nil { return err }
	if verdictHash != gateHash { return fmt.Errorf("%w: publication gate differs from the selected migration generation", gate.ErrRefused) }
	review, err := g.d.Review(ctx, transcript.ReviewData{Run: t.run, Report: generation.Review.Report, Repo: t.repo.Name,
		SHA: sha, Verdict: "PASS", Generation: generation.ID})
	if err != nil { return fmt.Errorf("%w: current native full review: %w", gate.ErrRefused, err) }
	if !reflect.DeepEqual(review, generation.Review) { return fmt.Errorf("%w: publication native full review changed", gate.ErrRefused) }
	return g.d.Checker.RequirePolicyMetadata(ctx, gate.RunData{Checkout: t.checkout, SHA: sha, RunBase: t.run.WorktreeBase,
		Overrides: t.repo.ProfileOverrides, Red: generation.Proof, Migration: &proposal}, verdict)
}
