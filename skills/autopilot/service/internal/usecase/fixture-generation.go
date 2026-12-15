package usecase

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/transcript"
)

type ReplaceFixtureData struct {
	Key domain.IssueKey
	Repo string
	Receipt string
	Review string
}

func (g *Gate) ReplaceFixture(ctx context.Context, d ReplaceFixtureData) (domain.FixtureGeneration, error) {
	if g.d.Guard != nil { defer g.d.Guard.LockRun(d.Key)() }
	release, err := g.claim(d.Key, d.Repo)
	if err != nil { return domain.FixtureGeneration{}, err }
	defer release()
	t, err := g.target(ctx, d.Key, d.Repo)
	if err != nil { return domain.FixtureGeneration{}, err }
	if g.d.Fixtures == nil || g.d.FixtureGit == nil || g.d.Review == nil { return domain.FixtureGeneration{}, fmt.Errorf("%w: fixture generation service is unavailable", gate.ErrRefused) }
	if t.run.Phase != "review" && t.run.Phase != qaPhase { return domain.FixtureGeneration{}, fmt.Errorf("%w: fixture replacement requires review or QA", gate.ErrRefused) }
	repos, err := g.d.Runs.Repos(ctx, d.Key)
	if err != nil { return domain.FixtureGeneration{}, err }
	var proof domain.RedBase
	for _, repo := range repos {
		if repo.Repo != d.Repo { continue }
		if repo.PRURL != "" { return domain.FixtureGeneration{}, fmt.Errorf("%w: fixture replacement must precede publication", gate.ErrRefused) }
		proof = redProof(repo)
	}
	checkpoint, ok := proof.FixtureCheckpoint()
	if !ok || checkpoint.Receipt != d.Receipt || len(checkpoint.Audits) != 2 { return domain.FixtureGeneration{}, fmt.Errorf("%w: replacement requires the exact accepted fixture predecessor", gate.ErrRefused) }
	previous, err := g.d.Fixtures.Latest(ctx, d.Key, d.Repo)
	if err != nil { return domain.FixtureGeneration{}, err }
	if previous.ID != "" && previous.Stage != "reviewed" { return domain.FixtureGeneration{}, fmt.Errorf("%w: an unfinished fixture generation already exists", gate.ErrRefused) }
	if previous.ID != "" {
		if !reflect.DeepEqual(previous.Proof, proof) { return domain.FixtureGeneration{}, fmt.Errorf("%w: fixture predecessor changed during selection", gate.ErrRefused) }
		if previous.Outcome != "FAIL" { return domain.FixtureGeneration{}, fmt.Errorf("%w: replacement requires a rejected generation", gate.ErrRefused) }
		if err := g.fixtureHistory(ctx, t.run, d.Repo, previous); err != nil { return domain.FixtureGeneration{}, err }
	}
	verdict, err := g.d.Verdicts.Latest(ctx, d.Key, d.Repo)
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot read rejected fixture gate: %w", err) }
	if verdict.SHA != proof.TestsSHA || !verdict.Passed() { return domain.FixtureGeneration{}, fmt.Errorf("%w: normal review requires predecessor gate PASS", gate.ErrRefused) }
	report, err := fixtureReportPath(t.run, d.Review)
	if err != nil { return domain.FixtureGeneration{}, err }
	review, err := g.d.Review(ctx, transcript.ReviewData{Run:t.run, Report:report, Repo:d.Repo, SHA:proof.TestsSHA, Verdict:"FAIL", Generation:previous.ID})
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("%w: native full-review rejection: %w", gate.ErrRefused, err) }
	actor := checkpoint.Audits[1]
	if review.Child != actor.Child || review.Coordinator != actor.Coordinator || review.Harness != actor.Harness || review.StartedAt < verdict.CreatedAt.UnixMilli() { return domain.FixtureGeneration{}, fmt.Errorf("%w: rejection must follow the gate in the same native reviewer", gate.ErrRefused) }
	if previous.ID != "" && !reflect.DeepEqual(review, previous.Review) { return domain.FixtureGeneration{}, fmt.Errorf("%w: rejection differs from the stored generation review", gate.ErrRefused) }
	body, err := os.ReadFile(report)
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot preserve rejection: %w", err) }
	blocking, routes := false, 0
	for _, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == "### Blocking" { blocking = true; continue }
		if strings.HasPrefix(strings.TrimSpace(line), "### ") { blocking = false }
		if !blocking { continue }
		for _, route := range regexp.MustCompile(`(?i)\broute:?\s+(qa-verify|implement)\b`).FindAllStringSubmatch(strings.ReplaceAll(line, "*", ""), -1) {
			if route[1] != "qa-verify" { return domain.FixtureGeneration{}, fmt.Errorf("%w: product findings require the ordinary fix path", gate.ErrRefused) }
			routes++
		}
	}
	if routes == 0 { return domain.FixtureGeneration{}, fmt.Errorf("%w: replacement requires QA-owned blocking findings", gate.ErrRefused) }
	tree, err := g.d.FixtureGit.FixtureTree(ctx, t.checkout, t.repo.DefaultBranch)
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("%w: %w", gate.ErrRefused, err) }
	if tree.Head != proof.TestsSHA || tree.Branch == t.repo.DefaultBranch { return domain.FixtureGeneration{}, fmt.Errorf("%w: replacement requires the clean rejected branch", gate.ErrRefused) }
	if tree.Default == proof.TestsSHA { return domain.FixtureGeneration{}, fmt.Errorf("%w: rejected fixtures already reached the default branch", gate.ErrRefused) }
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot allocate fixture generation: %w", err) }
	id := fmt.Sprintf("%x", nonce)
	next := domain.FixtureGeneration{ID:id, Stage:"reserved", Before:tree.Default, Branch:fmt.Sprintf("autopilot/fixture/%s", id), RejectedBranch:tree.Branch, Predecessor:proof, Rejection:review}
	if previous.ID != "" {
		next.ArchiveHistory = maps.Clone(previous.ArchiveHistory)
		if next.ArchiveHistory == nil { next.ArchiveHistory = map[string]string{} }
		next.ArchiveHistory[previous.ID] = previous.ArchiveHash
	}
	archive, err := g.fixtureArchive(fixtureArchiveData{run:t.run, repo:d.Repo, generation:next, verdict:verdict})
	if err != nil { return domain.FixtureGeneration{}, err }
	dir := filepath.Join(engine.RunFolder(t.run.WorktreeBase), "fixture-generations", d.Repo, id)
	if err := os.MkdirAll(dir, 0o700); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot create generation archive: %w", err) }
	if err := writeFixtureEvidence(filepath.Join(dir, "predecessor.json"), archive); err != nil { return domain.FixtureGeneration{}, err }
	next.ArchiveHash = fmt.Sprintf("%x", sha256.Sum256(archive))
	again, err := g.d.Review(ctx, transcript.ReviewData{Run:t.run, Report:report, Repo:d.Repo, SHA:proof.TestsSHA, Verdict:"FAIL", Generation:previous.ID})
	if err != nil { return domain.FixtureGeneration{}, err }
	if !reflect.DeepEqual(again, review) { return domain.FixtureGeneration{}, fmt.Errorf("%w: rejection changed during reservation", gate.ErrRefused) }
	return g.d.Fixtures.Append(ctx, repository.AppendFixtureData{Run:t.run, Repo:d.Repo, Expected:previous.Revision, Next:next, Now:g.d.Now()})
}

func (g *Gate) PrepareFixture(ctx context.Context, key domain.IssueKey, repo, id string) (domain.FixtureGeneration, error) {
	if g.d.Guard != nil { defer g.d.Guard.LockRun(key)() }
	release, err := g.claim(key, repo)
	if err != nil { return domain.FixtureGeneration{}, err }
	defer release()
	t, generation, err := g.fixtureGeneration(ctx, key, repo, id)
	if err != nil { return domain.FixtureGeneration{}, err }
	if generation.Stage != "reserved" { return domain.FixtureGeneration{}, fmt.Errorf("%w: generation is not awaiting branch preparation", gate.ErrRefused) }
	if g.d.FixtureGit == nil { return domain.FixtureGeneration{}, fmt.Errorf("%w: fixture branch service is unavailable", gate.ErrRefused) }
	if err := g.d.FixtureGit.PrepareFixture(ctx, git.PrepareFixtureData{Dir:t.checkout, DefaultBranch:t.repo.DefaultBranch, Before:generation.Before, Branch:generation.Branch, RejectedBranch:generation.RejectedBranch, RejectedSHA:generation.Predecessor.TestsSHA}); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("%w: %w", gate.ErrRefused, err) }
	generation.Stage = "prepared"
	return g.d.Fixtures.Append(ctx, repository.AppendFixtureData{Run:t.run, Repo:repo, Expected:generation.Revision, Next:generation, Now:g.d.Now()})
}

func (g *Gate) fixtureGeneration(ctx context.Context, key domain.IssueKey, repo, id string) (gateTarget, domain.FixtureGeneration, error) {
	t, err := g.target(ctx, key, repo)
	if err != nil { return gateTarget{}, domain.FixtureGeneration{}, err }
	if g.d.Fixtures == nil || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(id) { return gateTarget{}, domain.FixtureGeneration{}, fmt.Errorf("%w: missing service fixture generation", gate.ErrRefused) }
	generation, err := g.d.Fixtures.Latest(ctx, key, repo)
	if err != nil { return gateTarget{}, domain.FixtureGeneration{}, err }
	if generation.ID != id { return gateTarget{}, domain.FixtureGeneration{}, fmt.Errorf("%w: stale fixture generation", gate.ErrRefused) }
	if err := g.fixtureHistory(ctx, t.run, repo, generation); err != nil { return gateTarget{}, domain.FixtureGeneration{}, err }
	if g.d.FixtureGit == nil { return gateTarget{}, domain.FixtureGeneration{}, fmt.Errorf("%w: fixture branch verifier unavailable", gate.ErrRefused) }
	if err := g.d.FixtureGit.FixtureRef(ctx, t.checkout, generation.RejectedBranch, generation.Predecessor.TestsSHA); err != nil { return gateTarget{}, domain.FixtureGeneration{}, fmt.Errorf("%w: %w", gate.ErrRefused, err) }
	return t, generation, nil
}

func (g *Gate) fixtureHistory(ctx context.Context, run domain.Run, repo string, generation domain.FixtureGeneration) error {
	archives := maps.Clone(generation.ArchiveHistory)
	if archives == nil { archives = map[string]string{} }
	archives[generation.ID] = generation.ArchiveHash
	for id, hash := range archives {
		if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(id) { return fmt.Errorf("%w: invalid historical fixture generation", gate.ErrRefused) }
		body, err := os.ReadFile(filepath.Join(engine.RunFolder(run.WorktreeBase), "fixture-generations", repo, id, "predecessor.json"))
		if err != nil { return fmt.Errorf("cannot read immutable fixture predecessor archive: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(body)) != hash { return fmt.Errorf("%w: fixture predecessor archive changed", gate.ErrRefused) }
		var predecessor struct { Proof domain.RedBase; Branch string }
		if err := json.Unmarshal(body, &predecessor); err != nil { return fmt.Errorf("cannot decode fixture history: %w", err) }
		if g.d.FixtureGit == nil { return fmt.Errorf("%w: fixture history verifier unavailable", gate.ErrRefused) }
		if err := g.d.FixtureGit.FixtureRef(ctx, filepath.Join(run.WorktreeBase, repo), predecessor.Branch, predecessor.Proof.TestsSHA); err != nil { return fmt.Errorf("%w: historical fixture ref changed: %w", gate.ErrRefused, err) }
	}
	checkpoint, ok := generation.Predecessor.FixtureCheckpoint()
	if !ok { return fmt.Errorf("%w: missing predecessor fixture receipt", gate.ErrRefused) }
	for name, hash := range map[string]string{"criteria.json":checkpoint.Binding.CriteriaHash, "qa-tests.json":checkpoint.Binding.OwnershipHash} {
		body, err := os.ReadFile(filepath.Join(engine.RunFolder(run.WorktreeBase), name))
		if err != nil { return fmt.Errorf("cannot read frozen fixture metadata: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(body)) != hash { return fmt.Errorf("%w: fixture criteria or ownership changed across generations", gate.ErrRefused) }
	}
	if run.AgentSession != "" && run.AgentSession != generation.Rejection.Coordinator { return fmt.Errorf("%w: fixture coordinator lineage changed", gate.ErrRefused) }
	return nil
}

type fixtureArchiveData struct {
	run domain.Run
	repo string
	generation domain.FixtureGeneration
	verdict domain.Verdict
}

func (g *Gate) fixtureArchive(d fixtureArchiveData) ([]byte, error) {
	run, repo, generation, verdict := d.run, d.repo, d.generation, d.verdict
	checkpoint, ok := generation.Predecessor.FixtureCheckpoint()
	if !ok { return nil, fmt.Errorf("%w: missing fixture predecessor", gate.ErrRefused) }
	receipt := checkpoint.Receipt
	checkpoint.Receipt = ""
	encoded, err := json.Marshal(checkpoint)
	if err != nil { return nil, fmt.Errorf("cannot verify predecessor receipt: %w", err) }
	if fmt.Sprintf("%x", sha256.Sum256(encoded)) != receipt { return nil, fmt.Errorf("%w: invalid predecessor receipt", gate.ErrRefused) }
	runFolder := engine.RunFolder(run.WorktreeBase)
	files := map[string][]byte{}
	for _, name := range []string{"criteria.json", "qa-tests.json"} {
		body, err := os.ReadFile(filepath.Join(runFolder, name))
		if err != nil { return nil, fmt.Errorf("cannot archive fixture metadata: %w", err) }
		files[name] = body
	}
	if fmt.Sprintf("%x", sha256.Sum256(files["criteria.json"])) != checkpoint.Binding.CriteriaHash || fmt.Sprintf("%x", sha256.Sum256(files["qa-tests.json"])) != checkpoint.Binding.OwnershipHash { return nil, fmt.Errorf("%w: predecessor criteria or ownership changed", gate.ErrRefused) }
	for _, audit := range checkpoint.Audits {
		body, err := os.ReadFile(audit.Report)
		if err != nil { return nil, fmt.Errorf("cannot archive predecessor equivalence report: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(body)) != audit.ReportHash { return nil, fmt.Errorf("%w: predecessor equivalence report changed", gate.ErrRefused) }
		files[audit.Report] = body
	}
	out := filepath.Join(runFolder, "red", repo)
	if checkpoint.Generation != "" { out = filepath.Join(out, "generations", checkpoint.Generation) }
	for name, hash := range checkpoint.Reports {
		body, err := os.ReadFile(filepath.Join(out, name, "junit.xml"))
		if err != nil { return nil, fmt.Errorf("cannot archive predecessor suite: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(body)) != hash { return nil, fmt.Errorf("%w: predecessor suite evidence changed", gate.ErrRefused) }
		files[name] = body
	}
	body, err := os.ReadFile(filepath.Join(runFolder, "fixture-acceptance", repo, fmt.Sprintf("%s.json", receipt)))
	if err != nil { return nil, fmt.Errorf("cannot preserve original fixture archive: %w", err) }
	var original struct { Proof domain.RedBase `json:"proof"` }
	if err := json.Unmarshal(body, &original); err != nil { return nil, fmt.Errorf("cannot decode predecessor archive: %w", err) }
	if !reflect.DeepEqual(original.Proof, generation.Predecessor) { return nil, fmt.Errorf("%w: predecessor archive and stored proof differ", gate.ErrRefused) }
	files["original-acceptance.json"] = body
	body, err = os.ReadFile(generation.Rejection.Report)
	if err != nil { return nil, fmt.Errorf("cannot archive rejection: %w", err) }
	if fmt.Sprintf("%x", sha256.Sum256(body)) != generation.Rejection.ReportHash { return nil, fmt.Errorf("%w: rejection report changed", gate.ErrRefused) }
	files["review.md"] = body
	body, err = json.Marshal(struct { Proof domain.RedBase; Branch string; Review domain.NativeAudit; Gate domain.Verdict; Files map[string][]byte }{Proof:generation.Predecessor, Branch:generation.RejectedBranch, Review:generation.Rejection, Gate:verdict, Files:files})
	if err != nil { return nil, fmt.Errorf("cannot encode immutable fixture predecessor: %w", err) }
	return body, nil
}

func fixtureReportPath(run domain.Run, report string) (string, error) {
	clean := filepath.Clean(report)
	if filepath.IsAbs(report) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "\\") { return "", fmt.Errorf("%w: review requires a safe run-relative report", gate.ErrRefused) }
	folder, err := filepath.EvalSymlinks(engine.RunFolder(run.WorktreeBase))
	if err != nil { return "", fmt.Errorf("cannot resolve review folder: %w", err) }
	return filepath.Join(folder, clean), nil
}

func writeFixtureEvidence(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil { return fmt.Errorf("cannot create immutable fixture evidence: %w", err) }
	_, writeErr := f.Write(body)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil { return fmt.Errorf("cannot write fixture evidence: %w", writeErr) }
	if syncErr != nil { return fmt.Errorf("cannot sync fixture evidence: %w", syncErr) }
	if closeErr != nil { return fmt.Errorf("cannot close fixture evidence: %w", closeErr) }
	return nil
}

type FixtureReviewData struct {
	Key domain.IssueKey
	Repo string
	Generation string
	Report string
	Verdict string
}

func (g *Gate) ReviewFixture(ctx context.Context, d FixtureReviewData) (domain.FixtureGeneration, error) {
	if g.d.Guard != nil { defer g.d.Guard.LockRun(d.Key)() }
	release, err := g.claim(d.Key, d.Repo)
	if err != nil { return domain.FixtureGeneration{}, err }
	defer release()
	t, generation, err := g.fixtureGeneration(ctx, d.Key, d.Repo, d.Generation)
	if err != nil { return domain.FixtureGeneration{}, err }
	if t.run.Phase != "review" || generation.Stage != "gated" || !generation.Gate.Passed() || generation.Gate.SHA != generation.Proof.TestsSHA { return domain.FixtureGeneration{}, fmt.Errorf("%w: full review requires this generation's exact-HEAD gate PASS and review phase", gate.ErrRefused) }
	if g.d.Review == nil || g.d.FixtureGit == nil { return domain.FixtureGeneration{}, fmt.Errorf("%w: native review service unavailable", gate.ErrRefused) }
	tree, err := g.d.FixtureGit.FixtureTree(ctx, t.checkout, t.repo.DefaultBranch)
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("%w: %w", gate.ErrRefused, err) }
	if tree.Branch != generation.Branch || tree.Head != generation.Proof.TestsSHA || tree.Default != generation.Before { return domain.FixtureGeneration{}, fmt.Errorf("%w: review branch, head or default baseline changed", gate.ErrRefused) }
	path, err := fixtureReportPath(t.run, d.Report)
	if err != nil { return domain.FixtureGeneration{}, err }
	review, err := g.d.Review(ctx, transcript.ReviewData{Run:t.run, Report:path, Repo:d.Repo, SHA:generation.Proof.TestsSHA, Verdict:d.Verdict, Generation:generation.ID})
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("%w: native full review: %w", gate.ErrRefused, err) }
	checkpoint, ok := generation.Proof.FixtureCheckpoint()
	if !ok || len(checkpoint.Audits) != 2 { return domain.FixtureGeneration{}, fmt.Errorf("%w: missing accepted fixture reviewers", gate.ErrRefused) }
	actor := checkpoint.Audits[1]
	if review.Child != actor.Child || review.Coordinator != actor.Coordinator || review.Harness != actor.Harness || review.Invocation == actor.Invocation || review.Report == actor.Report || review.StartedAt < generation.Gate.CreatedAt.UnixMilli() || review.StartedAt <= actor.CompletedAt { return domain.FixtureGeneration{}, fmt.Errorf("%w: full review must freshly follow the gate in the same native reviewer", gate.ErrRefused) }
	body, err := os.ReadFile(path)
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot archive generation full review: %w", err) }
	if fmt.Sprintf("%x", sha256.Sum256(body)) != review.ReportHash { return domain.FixtureGeneration{}, fmt.Errorf("%w: full review bytes changed", gate.ErrRefused) }
	archive, err := json.Marshal(struct { Review domain.NativeAudit; Body []byte }{Review:review, Body:body})
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot encode full review archive: %w", err) }
	if err := writeFixtureEvidence(filepath.Join(engine.RunFolder(t.run.WorktreeBase), "fixture-generations", d.Repo, generation.ID, fmt.Sprintf("review-%s.json", review.ReportHash)), archive); err != nil { return domain.FixtureGeneration{}, err }
	again, err := g.d.Review(ctx, transcript.ReviewData{Run:t.run, Report:path, Repo:d.Repo, SHA:generation.Proof.TestsSHA, Verdict:d.Verdict, Generation:generation.ID})
	if err != nil { return domain.FixtureGeneration{}, err }
	if !reflect.DeepEqual(review, again) { return domain.FixtureGeneration{}, fmt.Errorf("%w: full review provenance changed during registration", gate.ErrRefused) }
	generation.Stage, generation.Review, generation.Outcome = "reviewed", review, d.Verdict
	return g.d.Fixtures.Append(ctx, repository.AppendFixtureData{Run:t.run, Repo:d.Repo, Expected:generation.Revision, Next:generation, Now:g.d.Now()})
}

func (g *Gate) RequireFixture(ctx context.Context, key domain.IssueKey, repo, sha string) error {
	repos, err := g.d.Runs.Repos(ctx, key)
	if err != nil { return err }
	var generation domain.FixtureGeneration
	for _, r := range repos { if r.Repo == repo && r.Fixture != nil { generation = *r.Fixture } }
	if generation.ID == "" { return nil }
	release, err := g.claim(key, repo)
	if err != nil { return err }
	defer release()
	t, current, err := g.fixtureGeneration(ctx, key, repo, generation.ID)
	if err != nil { return err }
	if current.Revision != generation.Revision || generation.Stage != "reviewed" || generation.Outcome != "PASS" || generation.Proof.TestsSHA != sha || generation.Gate.SHA != sha || !generation.Gate.Passed() { return fmt.Errorf("%w: publication requires the active generation's acceptance, exact gate and native full-review PASS", gate.ErrRefused) }
	if g.d.Review == nil || g.d.FixtureGit == nil { return fmt.Errorf("%w: fixture publication verifier unavailable", gate.ErrRefused) }
	tree, err := g.d.FixtureGit.FixtureTree(ctx, t.checkout, t.repo.DefaultBranch)
	if err != nil { return fmt.Errorf("%w: %w", gate.ErrRefused, err) }
	if tree.Branch != generation.Branch || tree.Head != sha || tree.Default != generation.Before { return fmt.Errorf("%w: publication fixture branch or baseline changed", gate.ErrRefused) }
	checkpoint, ok := generation.Proof.FixtureCheckpoint()
	if !ok || checkpoint.Generation != generation.ID { return fmt.Errorf("%w: publication receipt belongs to another generation", gate.ErrRefused) }
	binding, err := g.d.Checker.FixtureBinding(ctx, gate.FixtureData{RedData:gate.RedData{Checkout:t.checkout, SHA:sha, RunBase:t.run.WorktreeBase, DefaultBranch:t.repo.DefaultBranch, Overrides:t.repo.ProfileOverrides}, Before:generation.Before, Generation:generation.ID})
	if err != nil { return err }
	if !reflect.DeepEqual(binding, checkpoint.Binding) { return fmt.Errorf("%w: accepted fixture inputs changed before publication", gate.ErrRefused) }
	archiveBody, err := os.ReadFile(filepath.Join(engine.RunFolder(t.run.WorktreeBase), "fixture-acceptance", repo, fmt.Sprintf("%s.json", checkpoint.Receipt)))
	if err != nil { return fmt.Errorf("cannot read active fixture acceptance archive: %w", err) }
	var accepted struct { Proof domain.RedBase `json:"proof"` }
	if err := json.Unmarshal(archiveBody, &accepted); err != nil { return fmt.Errorf("cannot decode active fixture acceptance: %w", err) }
	if !reflect.DeepEqual(accepted.Proof, generation.Proof) { return fmt.Errorf("%w: active fixture archive changed", gate.ErrRefused) }
	for name, hash := range checkpoint.Reports {
		body, err := os.ReadFile(filepath.Join(engine.RunFolder(t.run.WorktreeBase), "red", repo, "generations", generation.ID, name, "junit.xml"))
		if err != nil { return fmt.Errorf("cannot read generation suite evidence: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(body)) != hash { return fmt.Errorf("%w: accepted generation suite evidence changed", gate.ErrRefused) }
	}
	for _, audit := range checkpoint.Audits {
		body, err := os.ReadFile(audit.Report)
		if err != nil { return fmt.Errorf("cannot read generation equivalence report: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(body)) != audit.ReportHash { return fmt.Errorf("%w: accepted generation audit changed", gate.ErrRefused) }
	}
	review, err := g.d.Review(ctx, transcript.ReviewData{Run:t.run, Report:generation.Review.Report, Repo:repo, SHA:sha, Verdict:"PASS", Generation:generation.ID})
	if err != nil { return fmt.Errorf("%w: publication full review: %w", gate.ErrRefused, err) }
	if !reflect.DeepEqual(review, generation.Review) { return fmt.Errorf("%w: publication full review changed", gate.ErrRefused) }
	archiveBody, err = os.ReadFile(filepath.Join(engine.RunFolder(t.run.WorktreeBase), "fixture-generations", repo, generation.ID, fmt.Sprintf("review-%s.json", review.ReportHash)))
	if err != nil { return fmt.Errorf("cannot read generation full-review archive: %w", err) }
	var reviewed struct { Review domain.NativeAudit; Body []byte }
	if err := json.Unmarshal(archiveBody, &reviewed); err != nil { return fmt.Errorf("cannot decode full-review archive: %w", err) }
	if !reflect.DeepEqual(reviewed.Review, review) || fmt.Sprintf("%x", sha256.Sum256(reviewed.Body)) != review.ReportHash { return fmt.Errorf("%w: full-review archive changed", gate.ErrRefused) }
	return nil
}
