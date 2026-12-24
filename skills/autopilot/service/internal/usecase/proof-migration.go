package usecase

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/transcript"
)

var migrationHashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type ProofMigrationStateData struct {
	Key domain.IssueKey
	Repo string
	Receipt string
}

func (g *Gate) ProofMigrationState(ctx context.Context, d ProofMigrationStateData) (domain.ProofMigrationState, error) {
	t, err := g.target(ctx, d.Key, d.Repo)
	if err != nil { return domain.ProofMigrationState{}, fmt.Errorf("cannot inspect migration run: %w", err) }
	var current domain.ProofMigrationGeneration
	if g.d.Migrations != nil {
		current, err = g.d.Migrations.Latest(ctx, d.Key, d.Repo)
		if err != nil { return domain.ProofMigrationState{}, fmt.Errorf("cannot inspect migration state: %w", err) }
	} else {
		repos, err := g.d.Runs.Repos(ctx, d.Key)
		if err != nil { return domain.ProofMigrationState{}, fmt.Errorf("cannot inspect stored migration reference: %w", err) }
		for _, repo := range repos { if repo.Repo == d.Repo && repo.Migration != nil { current = *repo.Migration } }
	}
	if current.ID != "" {
		if current.Binding.Receipt != d.Receipt { return domain.ProofMigrationState{}, fmt.Errorf("%w: original migration receipt changed", gate.ErrRefused) }
		if _, err := g.migrationHistory(ctx, t, current); err != nil { return domain.ProofMigrationState{}, err }
		return domain.ProofMigrationState{Binding: current.Binding, BindingHash: current.BindingHash, Generation: &current}, nil
	}
	binding, _, _, err := g.migrationSource(ctx, t, d.Receipt)
	if err != nil { return domain.ProofMigrationState{}, err }
	hash, err := migrationHash(binding)
	if err != nil { return domain.ProofMigrationState{}, err }
	return domain.ProofMigrationState{Binding: binding, BindingHash: hash}, nil
}

type ReserveProofMigrationData struct {
	Key domain.IssueKey
	Repo string
	Receipt string
	Authorization string
	QAAudit string
	ReviewerAudit string
}

func (g *Gate) ReserveProofMigration(ctx context.Context, d ReserveProofMigrationData) (domain.ProofMigrationGeneration, error) {
	if g.d.Guard == nil || g.d.Migrations == nil || g.d.MigrationAudits == nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: guarded native migration service is unavailable", gate.ErrRefused) }
	release, err := g.claim(d.Key, d.Repo)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	defer release()
	defer g.d.Guard.LockRun(d.Key)()
	t, err := g.target(ctx, d.Key, d.Repo)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if t.run.Phase != qaPhase && !(t.run.Phase == "blocked" && t.run.PreviousPhase == qaPhase) {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: migration reservation requires QA or its genuine blocked checkpoint", gate.ErrRefused)
	}
	previous, err := g.d.Migrations.Latest(ctx, d.Key, d.Repo)
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot check existing migration: %w", err) }
	if previous.ID != "" { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: a migration already preserves this predecessor", gate.ErrRefused) }
	binding, proof, files, err := g.migrationSource(ctx, t, d.Receipt)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	hash, err := migrationHash(binding)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	approval, selector, err := g.migrationApproval(ctx, t.run, hash, d.Authorization)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	reports, bodies, err := migrationReports(t.run, []string{d.QAAudit, d.ReviewerAudit})
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	audits, err := g.d.MigrationAudits(ctx, transcript.ProofMigrationAuditsData{Run: t.run, Reports: reports, After: approval.CompletedAt, Kind: "failure", BindingHash: hash})
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: native failure attestation: %w", gate.ErrRefused, err) }
	if err := migrationAuditBodies(audits, reports, bodies); err != nil { return domain.ProofMigrationGeneration{}, err }
	if err := migrationAccounting(binding, bodies, nil); err != nil { return domain.ProofMigrationGeneration{}, err }
	var failure domain.ProofMigrationAudit
	if err := json.Unmarshal(bodies[0], &failure); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot decode measured failure binding: %w", err) }
	_, measured, err := migrationFile(t.run, failure.FailureReport)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if fmt.Sprintf("%x", sha256.Sum256(measured)) != failure.FailureHash { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: measured failure report changed", gate.ErrRefused) }
	files["measured-failure"] = measured
	files["authorization"] = selector
	files["failure-qa.json"], files["failure-reviewer.json"] = bodies[0], bodies[1]
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot allocate migration identity: %w", err) }
	approvalHash, err := migrationHash(approval)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	next := domain.ProofMigrationGeneration{Version: 1, ID: fmt.Sprintf("%x", nonce), Stage: "reserved", Binding: binding, BindingHash: hash,
		AuthorizationHash: approvalHash, Predecessor: proof, FailureAudits: audits}
	archive := proofMigrationArchive{Binding: binding, Predecessor: proof, Files: files, Approval: approval}
	body, err := json.Marshal(archive)
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot preserve migration predecessor: %w", err) }
	next.ArchiveHash = fmt.Sprintf("%x", sha256.Sum256(body))
	folder := migrationFolder(t.run, d.Repo, next.ID)
	if err := os.MkdirAll(folder, 0o700); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot create migration archive: %w", err) }
	if err := writeFixtureEvidence(filepath.Join(folder, "predecessor.json"), body); err != nil { return domain.ProofMigrationGeneration{}, err }
	again, _, _, err := g.migrationSource(ctx, t, d.Receipt)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if !reflect.DeepEqual(binding, again) { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: migration source changed during reservation", gate.ErrRefused) }
	if _, err := g.migrationHistory(ctx, t, next); err != nil { return domain.ProofMigrationGeneration{}, err }
	return g.d.Migrations.Append(ctx, repository.AppendProofMigrationData{Run: t.run, Repo: d.Repo, Next: next, Now: g.d.Now()})
}

type AcceptProofMigrationData struct {
	Key domain.IssueKey
	Repo string
	Generation string
	SHA string
	Proposal string
	QAAudit string
	ReviewerAudit string
}

func (g *Gate) AcceptProofMigration(ctx context.Context, d AcceptProofMigrationData) (domain.ProofMigrationGeneration, error) {
	if g.d.Guard == nil || g.d.MigrationAudits == nil || g.d.Checker == nil {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: guarded native migration proof service is unavailable", gate.ErrRefused)
	}
	release, err := g.claim(d.Key, d.Repo)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	defer release()
	t, generation, err := g.proofMigration(ctx, d.Key, d.Repo, d.Generation)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if t.run.Phase != qaPhase || !domain.QAStepActive(ctx, d.Key) {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: migration acceptance requires tracked QA admission", gate.ErrRefused)
	}
	_, body, err := migrationFile(t.run, d.Proposal)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	var proposal domain.ProofMigrationProposal
	if err := json.Unmarshal(body, &proposal); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot decode successor proposal: %w", err) }
	if proposal.Version != 1 || proposal.Generation != d.Generation || proposal.SHA != d.SHA || !regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`).MatchString(d.SHA) {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: migration proposal belongs to another generation or head", gate.ErrRefused)
	}
	reports, bodies, err := migrationReports(t.run, []string{d.QAAudit, d.ReviewerAudit})
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	expected := generation.FailureAudits
	if generation.Stage != "reserved" { expected = generation.Audits }
	after := max(expected[0].CompletedAt, expected[1].CompletedAt, generation.Gate.CreatedAt.UnixMilli(), generation.Review.CompletedAt)
	audits, err := g.d.MigrationAudits(ctx, transcript.ProofMigrationAuditsData{Run: t.run, Reports: reports, After: after, Kind: "carryover",
		BindingHash: generation.BindingHash, Generation: generation.ID, SHA: d.SHA, ProposalHash: fmt.Sprintf("%x", sha256.Sum256(body)), Expected: expected})
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: native carryover attestation: %w", gate.ErrRefused, err) }
	if err := migrationAuditBodies(audits, reports, bodies); err != nil { return domain.ProofMigrationGeneration{}, err }
	if err := migrationAccounting(generation.Binding, bodies, &proposal); err != nil { return domain.ProofMigrationGeneration{}, err }
	original, err := g.migrationHistory(ctx, t, generation)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	for _, body := range bodies {
		var audit domain.ProofMigrationAudit
		if err := json.Unmarshal(body, &audit); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot compare original failure: %w", err) }
		if audit.FailureHash != fmt.Sprintf("%x", sha256.Sum256(original.Files["measured-failure"])) {
			return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: carryover changed the measured predecessor failure", gate.ErrRefused)
		}
	}
	source := engine.ProofMigrationSourceData{Repo: t.checkout, Base: t.run.WorktreeBase, Receipt: generation.Binding.Receipt, Accepted: generation.Proof.TestsSHA}
	if err := engine.ProofMigrationCandidate(ctx, source, proposal); err != nil {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: %w", gate.ErrRefused, err)
	}
	proposalHash := fmt.Sprintf("%x", sha256.Sum256(body))
	folder := migrationFolder(t.run, d.Repo, generation.ID)
	proposalName := fmt.Sprintf("proposal-%s.json", proposalHash)
	if _, exists := generation.Reports[proposalName]; !exists {
		if err := writeFixtureEvidence(filepath.Join(folder, proposalName), body); err != nil { return domain.ProofMigrationGeneration{}, err }
	}
	attempt, err := os.MkdirTemp(folder, "accept-")
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot allocate immutable migration attempt: %w", err) }
	auditArchive, err := json.Marshal(migrationAttemptAudits{Audits: audits, Bodies: bodies})
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot preserve native carryover reports: %w", err) }
	if err := writeFixtureEvidence(filepath.Join(attempt, "audits.json"), auditArchive); err != nil { return domain.ProofMigrationGeneration{}, err }
	proof, proofErr := g.d.Checker.ProveMigration(ctx, gate.ProofMigrationData{RunData: gate.RunData{Checkout: t.checkout, SHA: d.SHA, RunBase: t.run.WorktreeBase,
		DefaultBranch: t.repo.DefaultBranch, Overrides: t.repo.ProfileOverrides, Out: filepath.Join(attempt, "proof")},
		Binding: generation.Binding, Predecessor: generation.Predecessor, Proposal: proposal, Selected: generation.Proof})
	result := struct { Proof domain.RedBase; Error string }{Proof: proof}
	if proofErr != nil { result.Error = proofErr.Error() }
	resultBody, err := json.Marshal(result)
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot preserve migration proof result: %w", err) }
	if err := writeFixtureEvidence(filepath.Join(attempt, "result.json"), resultBody); err != nil { return domain.ProofMigrationGeneration{}, err }
	next := generation
	next.Reports = maps.Clone(generation.Reports)
	if next.Reports == nil { next.Reports = map[string]string{} }
	next.Reports[proposalName] = proposalHash
	if err := migrationSealReports(folder, folder, next.Reports); err != nil { return domain.ProofMigrationGeneration{}, err }
	if g.d.Guard != nil { defer g.d.Guard.LockRun(d.Key)() }
	current, err := g.target(ctx, d.Key, d.Repo)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if !t.run.FixtureCompletionMatches(current.run, domain.QAStepActive(ctx, d.Key)) { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: migration run changed before proof storage", gate.ErrRefused) }
	if _, err := g.migrationHistory(ctx, current, generation); err != nil { return domain.ProofMigrationGeneration{}, err }
	_, currentBody, err := migrationFile(current.run, d.Proposal)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if !reflect.DeepEqual(body, currentBody) { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: proposal changed during proof", gate.ErrRefused) }
	finalAudits, err := g.d.MigrationAudits(ctx, transcript.ProofMigrationAuditsData{Run: current.run, Reports: reports, After: after, Kind: "carryover",
		BindingHash: generation.BindingHash, Generation: generation.ID, SHA: d.SHA, ProposalHash: proposalHash, Expected: expected})
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot recheck final migration provenance: %w", err) }
	if !reflect.DeepEqual(finalAudits, audits) { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: native carryover changed during proof", gate.ErrRefused) }
	if err := engine.ProofMigrationCandidate(ctx, source, proposal); err != nil {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: candidate changed during proof: %w", gate.ErrRefused, err)
	}
	if proofErr == nil {
		if err := g.d.Checker.RequireMigrationHead(ctx, gate.RunData{Checkout: current.checkout, SHA: proposal.SHA, RunBase: current.run.WorktreeBase,
			Overrides: current.repo.ProfileOverrides, Red: proof, Migration: &proposal}); err != nil { return domain.ProofMigrationGeneration{}, err }
		next.Stage, next.ProposalHash, next.Audits, next.Proof = "accepted", proposalHash, audits, proof
		next.Gate, next.Review, next.Outcome = domain.Verdict{}, domain.NativeAudit{}, ""
	} else if generation.Stage != "reserved" {
		next.Stage = "accepted"
		next.Gate, next.Review, next.Outcome = domain.Verdict{}, domain.NativeAudit{}, ""
	}
	stored, err := g.d.Migrations.Append(ctx, repository.AppendProofMigrationData{Run: current.run, Repo: d.Repo, Expected: generation.Revision, Next: next, Now: g.d.Now()})
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot preserve migration attempt: %w", err) }
	if proofErr != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("migration proof failed; attempt preserved: %w", proofErr) }
	return stored, nil
}

type ReviewProofMigrationData struct {
	Key domain.IssueKey
	Repo string
	Generation string
	Report string
	Verdict string
}

func (g *Gate) ReviewProofMigration(ctx context.Context, d ReviewProofMigrationData) (domain.ProofMigrationGeneration, error) {
	if g.d.Guard == nil || g.d.Checker == nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: migration run guard or checker is unavailable", gate.ErrRefused) }
	release, err := g.claim(d.Key, d.Repo)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	defer release()
	if g.d.Guard != nil { defer g.d.Guard.LockRun(d.Key)() }
	t, generation, err := g.proofMigration(ctx, d.Key, d.Repo, d.Generation)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if t.run.Phase != "review" || generation.Stage != "gated" || !generation.Gate.Passed() || g.d.Review == nil {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: migration review requires its exact-HEAD gate PASS", gate.ErrRefused)
	}
	proposal, err := g.migrationProposal(ctx, t, generation)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if err := g.d.Checker.RequireMigrationHead(ctx, gate.RunData{Checkout: t.checkout, SHA: generation.Gate.SHA, RunBase: t.run.WorktreeBase,
		Overrides: t.repo.ProfileOverrides, Red: generation.Proof, Migration: &proposal}); err != nil { return domain.ProofMigrationGeneration{}, err }
	report, body, err := migrationFile(t.run, d.Report)
	if err != nil { return domain.ProofMigrationGeneration{}, err }
	if !strings.Contains(string(body), fmt.Sprintf("Generation: `%s`.", generation.ID)) { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: full review must name this generation", gate.ErrRefused) }
	review, err := g.d.Review(ctx, transcript.ReviewData{Run: t.run, Report: report, Repo: d.Repo, SHA: generation.Gate.SHA, Verdict: d.Verdict, Generation: generation.ID})
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: native migration full review: %w", gate.ErrRefused, err) }
	if review.Report != report || review.ReportHash != fmt.Sprintf("%x", sha256.Sum256(body)) {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: full review bytes changed during authentication", gate.ErrRefused)
	}
	actor := generation.Audits[1]
	if review.Child != actor.Child || review.Coordinator != actor.Coordinator || review.Harness != actor.Harness || review.Invocation == actor.Invocation ||
		review.StartedAt <= actor.CompletedAt || review.StartedAt < generation.Gate.CreatedAt.UnixMilli() {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: fresh full review must follow the gate in the original reviewer", gate.ErrRefused)
	}
	if _, err := g.migrationHistory(ctx, t, generation); err != nil { return domain.ProofMigrationGeneration{}, err }
	name := fmt.Sprintf("review-%s.json", review.ReportHash)
	archive, err := json.Marshal(struct { Review domain.NativeAudit; Body []byte }{Review: review, Body: body})
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot preserve migration full review: %w", err) }
	if err := writeFixtureEvidence(filepath.Join(migrationFolder(t.run, d.Repo, generation.ID), name), archive); err != nil { return domain.ProofMigrationGeneration{}, err }
	again, err := g.d.Review(ctx, transcript.ReviewData{Run: t.run, Report: report, Repo: d.Repo, SHA: generation.Gate.SHA, Verdict: d.Verdict, Generation: generation.ID})
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot recheck native migration full review: %w", err) }
	if !reflect.DeepEqual(review, again) { return domain.ProofMigrationGeneration{}, fmt.Errorf("%w: full review changed before registration", gate.ErrRefused) }
	generation.Reports = maps.Clone(generation.Reports)
	generation.Reports[name] = fmt.Sprintf("%x", sha256.Sum256(archive))
	generation.Stage, generation.Review, generation.Outcome = "reviewed", review, d.Verdict
	if err := g.d.Checker.RequireMigrationHead(ctx, gate.RunData{Checkout: t.checkout, SHA: generation.Gate.SHA, RunBase: t.run.WorktreeBase,
		Overrides: t.repo.ProfileOverrides, Red: generation.Proof, Migration: &proposal}); err != nil { return domain.ProofMigrationGeneration{}, err }
	return g.d.Migrations.Append(ctx, repository.AppendProofMigrationData{Run: t.run, Repo: d.Repo, Expected: generation.Revision, Next: generation, Now: g.d.Now()})
}

func migrationHash(value any) (string, error) {
	body, err := json.Marshal(value)
	if err != nil { return "", fmt.Errorf("cannot bind migration evidence: %w", err) }
	return fmt.Sprintf("%x", sha256.Sum256(body)), nil
}

func migrationFolder(run domain.Run, repo, id string) string {
	return filepath.Join(engine.RunFolder(run.WorktreeBase), "proof-migrations", repo, id)
}

func migrationFile(run domain.Run, name string) (string, []byte, error) {
	path, err := fixtureReportPath(run, name)
	if err != nil { return "", nil, err }
	real, err := filepath.EvalSymlinks(path)
	if err != nil { return "", nil, fmt.Errorf("cannot resolve migration evidence: %w", err) }
	if real != path { return "", nil, fmt.Errorf("%w: migration evidence must use its physical path", gate.ErrRefused) }
	info, err := os.Lstat(path)
	if err != nil { return "", nil, fmt.Errorf("cannot inspect migration evidence: %w", err) }
	if !info.Mode().IsRegular() || info.Size() > 16<<20 { return "", nil, fmt.Errorf("%w: migration evidence must be a bounded regular file", gate.ErrRefused) }
	f, err := os.Open(path)
	if err != nil { return "", nil, fmt.Errorf("cannot open migration evidence: %w", err) }
	body, readErr := io.ReadAll(io.LimitReader(f, (16<<20)+1))
	closeErr := f.Close()
	if readErr != nil { return "", nil, fmt.Errorf("cannot read migration evidence: %w", readErr) }
	if closeErr != nil { return "", nil, fmt.Errorf("cannot close migration evidence: %w", closeErr) }
	if len(body) > 16<<20 { return "", nil, fmt.Errorf("%w: migration evidence exceeds its bound", gate.ErrRefused) }
	return path, body, nil
}

func migrationReports(run domain.Run, names []string) ([]string, [][]byte, error) {
	var paths []string
	var bodies [][]byte
	for _, name := range names {
		path, body, err := migrationFile(run, name)
		if err != nil { return nil, nil, err }
		paths, bodies = append(paths, path), append(bodies, body)
	}
	return paths, bodies, nil
}

func migrationAuditBodies(audits []domain.NativeAudit, paths []string, bodies [][]byte) error {
	if len(audits) != 2 || len(paths) != 2 || len(bodies) != 2 { return fmt.Errorf("%w: incomplete native migration reports", gate.ErrRefused) }
	for i, audit := range audits {
		if audit.Report != paths[i] || audit.ReportHash != fmt.Sprintf("%x", sha256.Sum256(bodies[i])) ||
			audit.StartedAt <= 0 || audit.CompletedAt < audit.StartedAt || audit.Evidence == "" ||
			audit.EvidenceHash != fmt.Sprintf("%x", sha256.Sum256([]byte(audit.Evidence))) {
			return fmt.Errorf("%w: native migration report changed during authentication", gate.ErrRefused)
		}
	}
	return nil
}

func (g *Gate) migrationSource(ctx context.Context, t gateTarget, receipt string) (domain.ProofMigrationBinding, domain.RedBase, map[string][]byte, error) {
	repos, err := g.d.Runs.Repos(ctx, t.run.IssueKey)
	if err != nil { return domain.ProofMigrationBinding{}, domain.RedBase{}, nil, fmt.Errorf("cannot read original migration proof: %w", err) }
	var proof domain.RedBase
	for _, repo := range repos {
		if repo.Repo != t.repo.Name { continue }
		if repo.Fixture != nil || repo.PRURL != "" { return domain.ProofMigrationBinding{}, proof, nil, fmt.Errorf("%w: migration requires unpublished ordinary proof", gate.ErrRefused) }
		proof = redProof(repo)
	}
	for _, claim := range proof.CriteriaTests {
		if claim.Fixture != nil || claim.Proof == "fixture" || claim.Requirement == "fixture-migration" {
			return domain.ProofMigrationBinding{}, proof, nil, fmt.Errorf("%w: fixture evidence cannot enter ordinary migration", gate.ErrRefused)
		}
	}
	if _, fixture := proof.FixtureCheckpoint(); fixture || proof.TestsSHA == "" || len(proof.TestIDs) == 0 || len(proof.CriteriaTests) == 0 {
		return domain.ProofMigrationBinding{}, proof, nil, fmt.Errorf("%w: migration requires an existing ordinary assertion-red predecessor", gate.ErrRefused)
	}
	if err := gate.CheckMigrationPredecessor(t.run.WorktreeBase, proof); err != nil { return domain.ProofMigrationBinding{}, proof, nil, err }
	binding, files, err := engine.ProofMigrationSource(ctx, engine.ProofMigrationSourceData{Repo: t.checkout, Base: t.run.WorktreeBase, Receipt: receipt})
	if err != nil { return binding, proof, nil, fmt.Errorf("%w: %w", gate.ErrRefused, err) }
	files["proof.json"], err = json.Marshal(proof)
	if err != nil { return binding, proof, nil, fmt.Errorf("cannot preserve original proof: %w", err) }
	binding.ProofHash = fmt.Sprintf("%x", sha256.Sum256(files["proof.json"]))
	return binding, proof, files, nil
}

func (g *Gate) migrationApproval(ctx context.Context, run domain.Run, binding, name string) (domain.NativeAudit, []byte, error) {
	path, body, err := migrationFile(run, name)
	if err != nil { return domain.NativeAudit{}, nil, err }
	var source struct { Version int `json:"version"`; BindingHash string `json:"binding_hash"`; OwnerAsk domain.AskID `json:"owner_ask"` }
	if err := json.Unmarshal(body, &source); err != nil { return domain.NativeAudit{}, nil, fmt.Errorf("cannot decode migration authorization: %w", err) }
	if source.Version != 1 || source.BindingHash != binding { return domain.NativeAudit{}, nil, fmt.Errorf("%w: owner approval belongs to another source binding", gate.ErrRefused) }
	if source.OwnerAsk != 0 {
		if g.d.OwnerAsks == nil { return domain.NativeAudit{}, nil, fmt.Errorf("%w: native owner ask service is unavailable", gate.ErrRefused) }
		ask, err := g.d.OwnerAsks.Find(ctx, source.OwnerAsk)
		if err != nil { return domain.NativeAudit{}, nil, fmt.Errorf("cannot read real migration owner ask: %w", err) }
		if ask.IssueKey != run.IssueKey || ask.Status != domain.AskAnswered || ask.Answer != "Allow audited migration" ||
			ask.Question != transcript.ProofMigrationQuestion(run.IssueKey) || ask.ClosedAt.IsZero() || ask.CreatedAt.IsZero() ||
			ask.ClosedAt.Before(ask.CreatedAt) || (ask.AnsweredBy != domain.AnsweredBySlack && ask.AnsweredBy != domain.AnsweredByAgterm) {
			return domain.NativeAudit{}, nil, fmt.Errorf("%w: migration requires genuine owner approval of the exact scope", gate.ErrRefused)
		}
		evidence, err := json.Marshal(ask)
		if err != nil { return domain.NativeAudit{}, nil, fmt.Errorf("cannot bind real owner ask: %w", err) }
		return domain.NativeAudit{Harness: run.NativeHarness(), Invocation: fmt.Sprintf("ask:%d", source.OwnerAsk), Report: path,
			ReportHash: fmt.Sprintf("%x", sha256.Sum256(body)), Evidence: string(evidence), EvidenceHash: fmt.Sprintf("%x", sha256.Sum256(evidence)),
			StartedAt: ask.CreatedAt.UnixMilli(), CompletedAt: ask.ClosedAt.UnixMilli()}, body, nil
	}
	if g.d.MigrationApproval == nil { return domain.NativeAudit{}, nil, fmt.Errorf("%w: native owner form verifier is unavailable", gate.ErrRefused) }
	approval, err := g.d.MigrationApproval(ctx, transcript.ProofMigrationApprovalData{Run: run, BindingHash: binding, Report: path})
	if err != nil { return domain.NativeAudit{}, nil, fmt.Errorf("%w: real owner authorization: %w", gate.ErrRefused, err) }
	return approval, body, nil
}

func migrationAccounting(binding domain.ProofMigrationBinding, bodies [][]byte, proposal *domain.ProofMigrationProposal) error {
	if len(bodies) != 2 { return fmt.Errorf("%w: two independent migration audits are required", gate.ErrRefused) }
	for _, body := range bodies {
		var audit domain.ProofMigrationAudit
		if err := json.Unmarshal(body, &audit); err != nil { return fmt.Errorf("cannot read migration accounting: %w", err) }
		var first domain.ProofMigrationAudit
		if err := json.Unmarshal(bodies[0], &first); err != nil { return fmt.Errorf("cannot compare migration failure binding: %w", err) }
		if audit.FailureReport != first.FailureReport || audit.FailureHash != first.FailureHash || !migrationHashPattern.MatchString(audit.FailureHash) {
			return fmt.Errorf("%w: independent audits must bind the same measured failure", gate.ErrRefused)
		}
		if len(audit.Files) != len(binding.Files) { return fmt.Errorf("%w: every original input needs explicit semantic/helper accounting", gate.ErrRefused) }
		if proposal != nil && !reflect.DeepEqual(audit.Files, proposal.Files) { return fmt.Errorf("%w: independent accounting differs from the exact successor proposal", gate.ErrRefused) }
		for _, file := range binding.Files {
			entry, found := audit.Files[file.Path]
			if !found || strings.TrimSpace(entry.Reason) == "" || len(entry.Assertions) == 0 || len(entry.Expectations) == 0 || len(entry.AfterFormerFailures) == 0 {
				return fmt.Errorf("%w: incomplete assertions, expectations or after-failure accounting for %s", gate.ErrRefused, file.Path)
			}
			for _, entries := range []map[string]string{entry.Assertions, entry.Expectations, entry.AfterFormerFailures} {
				for anchor, explanation := range entries {
					if strings.TrimSpace(anchor) == "" || strings.TrimSpace(explanation) == "" { return fmt.Errorf("%w: empty semantic migration accounting", gate.ErrRefused) }
				}
			}
			if proposal != nil {
				kind, reason, valid := strings.Cut(entry.Reason, ":")
				if !valid || strings.TrimSpace(reason) == "" { return fmt.Errorf("%w: migration needs a named deletion or consolidation reason", gate.ErrRefused) }
				switch kind {
				case "duplicate", "meta-only", "obsolete":
				case "consolidated", "retained", "helper":
					if len(entry.Successors) == 0 { return fmt.Errorf("%w: unique behavior or helper has no successor", gate.ErrRefused) }
				default:
					return fmt.Errorf("%w: unsupported migration disposition", gate.ErrRefused)
				}
				for _, helper := range entry.Helpers {
					if _, exists := proposal.Files[helper]; !exists { return fmt.Errorf("%w: helper dependency has no disposition", gate.ErrRefused) }
				}
			}
		}
	}
	return nil
}

type proofMigrationArchive struct {
	Binding domain.ProofMigrationBinding
	Predecessor domain.RedBase
	Files map[string][]byte
	Approval domain.NativeAudit
}

type migrationAttemptAudits struct {
	Audits []domain.NativeAudit
	Bodies [][]byte
}

func (g *Gate) proofMigration(ctx context.Context, key domain.IssueKey, repo, id string) (gateTarget, domain.ProofMigrationGeneration, error) {
	t, err := g.target(ctx, key, repo)
	if err != nil { return t, domain.ProofMigrationGeneration{}, err }
	if g.d.Migrations == nil || !migrationHashPattern.MatchString(id) { return t, domain.ProofMigrationGeneration{}, fmt.Errorf("%w: service-issued migration identity is required", gate.ErrRefused) }
	current, err := g.d.Migrations.Latest(ctx, key, repo)
	if err != nil { return t, current, fmt.Errorf("cannot read current migration: %w", err) }
	if current.ID != id { return t, current, fmt.Errorf("%w: stale migration identity", gate.ErrRefused) }
	if _, err := g.migrationHistory(ctx, t, current); err != nil { return t, current, err }
	return t, current, nil
}

func (g *Gate) migrationHistory(ctx context.Context, t gateTarget, generation domain.ProofMigrationGeneration) (proofMigrationArchive, error) {
	body, err := os.ReadFile(filepath.Join(migrationFolder(t.run, t.repo.Name, generation.ID), "predecessor.json"))
	if err != nil { return proofMigrationArchive{}, fmt.Errorf("cannot read immutable migration predecessor: %w", err) }
	bindingHash, err := migrationHash(generation.Binding)
	if err != nil { return proofMigrationArchive{}, err }
	if fmt.Sprintf("%x", sha256.Sum256(body)) != generation.ArchiveHash || bindingHash != generation.BindingHash {
		return proofMigrationArchive{}, fmt.Errorf("%w: migration predecessor or binding changed", gate.ErrRefused)
	}
	var archive proofMigrationArchive
	if err := json.Unmarshal(body, &archive); err != nil { return archive, fmt.Errorf("cannot decode migration predecessor: %w", err) }
	archiveApprovalHash, err := migrationHash(archive.Approval)
	if err != nil { return archive, err }
	if !reflect.DeepEqual(archive.Binding, generation.Binding) || !reflect.DeepEqual(archive.Predecessor, generation.Predecessor) ||
		archiveApprovalHash != generation.AuthorizationHash || len(generation.FailureAudits) != 2 {
		return archive, fmt.Errorf("%w: migration archive does not match its original proof or authority", gate.ErrRefused)
	}
	if generation.Stage != "reserved" && (len(generation.Audits) != 2 || generation.Proof.TestsSHA == "" ||
		len(generation.Proof.TestIDs) == 0 || !migrationHashPattern.MatchString(generation.ProposalHash)) {
		return archive, fmt.Errorf("%w: selected migration lacks complete native acceptance", gate.ErrRefused)
	}
	if err := engine.ProofMigrationHistory(ctx, engine.ProofMigrationSourceData{Repo: t.checkout, Base: t.run.WorktreeBase, Receipt: generation.Binding.Receipt}, generation.Binding); err != nil {
		return archive, fmt.Errorf("%w: %w", gate.ErrRefused, err)
	}
	for _, file := range generation.Binding.Files {
		if fmt.Sprintf("%x", sha256.Sum256(archive.Files[fmt.Sprintf("inputs/%s", file.Path)])) != file.Digest { return archive, fmt.Errorf("%w: original migration input archive changed", gate.ErrRefused) }
	}
	repos, err := g.d.Runs.Repos(ctx, t.run.IssueKey)
	if err != nil { return archive, fmt.Errorf("cannot recheck original migration proof: %w", err) }
	matched := false
	for _, repo := range repos {
		if repo.Repo != t.repo.Name { continue }
		proofHash, err := migrationHash(redProof(repo))
		if err != nil { return archive, err }
		matched = reflect.DeepEqual(redProof(repo), generation.Predecessor) && proofHash == generation.Binding.ProofHash && repo.Fixture == nil
	}
	if !matched { return archive, fmt.Errorf("%w: original ordinary proof changed", gate.ErrRefused) }
	for _, audit := range append(append([]domain.NativeAudit(nil), generation.FailureAudits...), generation.Audits...) {
		bytes, err := os.ReadFile(audit.Report)
		if err != nil { return archive, fmt.Errorf("cannot recheck immutable role report: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(bytes)) != audit.ReportHash || fmt.Sprintf("%x", sha256.Sum256([]byte(audit.Evidence))) != audit.EvidenceHash {
			return archive, fmt.Errorf("%w: authenticated migration report or native evidence changed", gate.ErrRefused)
		}
		if audit.Coordinator != generation.FailureAudits[0].Coordinator || t.run.AgentSession != "" && t.run.AgentSession != audit.Coordinator {
			return archive, fmt.Errorf("%w: original migration coordinator changed", gate.ErrRefused)
		}
	}
	root, err := filepath.EvalSymlinks(engine.RunFolder(t.run.WorktreeBase))
	if err != nil { return archive, fmt.Errorf("cannot resolve original migration authority folder: %w", err) }
	relative, err := filepath.Rel(root, archive.Approval.Report)
	if err != nil { return archive, fmt.Errorf("cannot rebind owner approval path: %w", err) }
	approval, _, err := g.migrationApproval(ctx, t.run, generation.BindingHash, relative)
	if err != nil { return archive, err }
	approvalHash, err := migrationHash(approval)
	if err != nil { return archive, err }
	if approvalHash != generation.AuthorizationHash { return archive, fmt.Errorf("%w: native owner approval changed", gate.ErrRefused) }
	for name, hash := range generation.Reports {
		if filepath.Clean(name) != name || filepath.IsAbs(name) || strings.HasPrefix(name, "..") { return archive, fmt.Errorf("%w: unsafe stored migration evidence", gate.ErrRefused) }
		bytes, err := os.ReadFile(filepath.Join(migrationFolder(t.run, t.repo.Name, generation.ID), name))
		if err != nil { return archive, fmt.Errorf("cannot read immutable migration report: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(bytes)) != hash { return archive, fmt.Errorf("%w: migration proof or review report changed", gate.ErrRefused) }
		if filepath.Base(name) == "audits.json" {
			var saved migrationAttemptAudits
			if err := json.Unmarshal(bytes, &saved); err != nil { return archive, fmt.Errorf("cannot read historical native migration reports: %w", err) }
			paths := make([]string, len(saved.Audits))
			for i, audit := range saved.Audits {
				paths[i] = audit.Report
				current, err := os.ReadFile(audit.Report)
				if err != nil { return archive, fmt.Errorf("cannot recheck historical native migration report: %w", err) }
				if fmt.Sprintf("%x", sha256.Sum256(current)) != audit.ReportHash { return archive, fmt.Errorf("%w: historical migration report changed", gate.ErrRefused) }
			}
			if err := migrationAuditBodies(saved.Audits, paths, saved.Bodies); err != nil { return archive, err }
		}
	}
	return archive, nil
}

func migrationSealReports(root, attempt string, reports map[string]string) error {
	err := filepath.WalkDir(attempt, func(path string, item os.DirEntry, walkErr error) error {
		if walkErr != nil { return walkErr }
		if item.IsDir() { return nil }
		info, err := item.Info()
		if err != nil { return err }
		if !info.Mode().IsRegular() || info.Size() > 64<<20 { return fmt.Errorf("migration report is not a bounded regular file") }
		body, err := os.ReadFile(path)
		if err != nil { return err }
		name, err := filepath.Rel(root, path)
		if err != nil { return err }
		hash := fmt.Sprintf("%x", sha256.Sum256(body))
		if previous, exists := reports[name]; exists && previous != hash {
			return fmt.Errorf("%w: immutable migration report changed: %s", gate.ErrRefused, name)
		}
		reports[name] = hash
		return os.Chmod(path, 0o400)
	})
	if err != nil { return fmt.Errorf("cannot seal migration attempt reports: %w", err) }
	return nil
}
