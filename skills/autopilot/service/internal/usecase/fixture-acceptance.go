package usecase

import (
	"bytes"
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
	"github.com/sadensmol/autopilot/internal/transcript"
)

type FixtureAcceptanceData struct {
	Generation string
	Key domain.IssueKey
	Repo string
	SHA string
	Before string
	QAAudit string
	ReviewerAudit string
}

func (g *Gate) AcceptFixture(ctx context.Context, d FixtureAcceptanceData) (domain.RedBase, error) {
	t, err := g.target(ctx, d.Key, d.Repo)
	if err != nil { return domain.RedBase{}, err }
	if t.run.Phase != qaPhase { return domain.RedBase{}, fmt.Errorf("%w: fixture acceptance requires phase QA", gate.ErrRefused) }
	release, err := g.claim(d.Key, d.Repo)
	if err != nil { return domain.RedBase{}, err }
	defer release()
	previous, err := g.previousProof(ctx, t.run, d.Repo)
	if err != nil { return domain.RedBase{}, err }
	var generation domain.FixtureGeneration
	if d.Generation != "" {
		_, generation, err = g.fixtureGeneration(ctx, d.Key, d.Repo, d.Generation)
		if err != nil { return domain.RedBase{}, err }
		if generation.Stage != "prepared" || d.Before != generation.Before { return domain.RedBase{}, fmt.Errorf("%w: fixture acceptance requires its prepared generation and pinned baseline", gate.ErrRefused) }
		if g.d.FixtureGit == nil { return domain.RedBase{}, fmt.Errorf("%w: fixture branch verifier is unavailable", gate.ErrRefused) }
		tree, err := g.d.FixtureGit.FixtureTree(ctx, t.checkout, t.repo.DefaultBranch)
		if err != nil { return domain.RedBase{}, fmt.Errorf("%w: %w", gate.ErrRefused, err) }
		if tree.Branch != generation.Branch || tree.Default != generation.Before || tree.Head != d.SHA { return domain.RedBase{}, fmt.Errorf("%w: generation branch or baseline changed", gate.ErrRefused) }
		previous = domain.RedBase{}
	} else if g.d.Fixtures != nil {
		active, err := g.d.Fixtures.Latest(ctx, d.Key, d.Repo)
		if err != nil { return domain.RedBase{}, err }
		if active.ID != "" { return domain.RedBase{}, fmt.Errorf("%w: fixture acceptance requires the active generation ID", gate.ErrRefused) }
	}
	data := gate.FixtureData{RedData: gate.RedData{Checkout: t.checkout, SHA: d.SHA, RunBase: t.run.WorktreeBase, DefaultBranch: t.repo.DefaultBranch, Previous: previous, Overrides: t.repo.ProfileOverrides, Out: filepath.Join(engine.RunFolder(t.run.WorktreeBase), "red", d.Repo)}, Before: d.Before}
	data.Generation = d.Generation
	if generation.ID != "" { data.Out = filepath.Join(data.Out, "generations", generation.ID) }
	binding, err := g.d.Checker.FixtureBinding(ctx, data)
	if err != nil { return domain.RedBase{}, err }
	reports := []string{d.QAAudit, d.ReviewerAudit}
	runFolder, err := filepath.EvalSymlinks(engine.RunFolder(t.run.WorktreeBase))
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot resolve fixture audit folder: %w", err) }
	for i, report := range reports {
		if filepath.IsAbs(report) { return domain.RedBase{}, fmt.Errorf("%w: audit report paths must be relative to the run folder", gate.ErrRefused) }
		clean := filepath.Clean(report)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "\\") { return domain.RedBase{}, fmt.Errorf("%w: unsafe audit report path", gate.ErrRefused) }
		reports[i] = filepath.Join(runFolder, clean)
	}
	auditData := fixtureAuditsData{run:t.run, binding:binding, reports:reports, after:generation.Rejection.CompletedAt}
	audits, bodies, err := g.fixtureAudits(ctx, auditData)
	if err != nil { return domain.RedBase{}, err }
	if generation.ID != "" {
		parent, ok := generation.Predecessor.FixtureCheckpoint()
		if !ok || len(parent.Audits) != 2 { return domain.RedBase{}, fmt.Errorf("%w: missing fixture actor lineage", gate.ErrRefused) }
		for i, audit := range audits {
			if audit.Child != parent.Audits[i].Child || audit.Coordinator != parent.Audits[i].Coordinator || audit.Harness != parent.Audits[i].Harness || audit.Invocation == parent.Audits[i].Invocation || audit.Report == parent.Audits[i].Report { return domain.RedBase{}, fmt.Errorf("%w: replacement requires fresh reports from the same native QA and reviewer", gate.ErrRefused) }
		}
	}
	proof, err := g.d.Checker.AcceptFixture(ctx, data)
	if err != nil { return domain.RedBase{}, err }
	again, _, err := g.fixtureAudits(ctx, auditData)
	if err != nil { return domain.RedBase{}, err }
	if !reflect.DeepEqual(audits, again) { return domain.RedBase{}, fmt.Errorf("%w: native audit provenance changed during acceptance", gate.ErrRefused) }
	last := &proof.CriteriaTests[len(proof.CriteriaTests)-1]
	if last.Fixture == nil { return domain.RedBase{}, fmt.Errorf("%w: fixture checker returned no checkpoint", gate.ErrRefused) }
	checkpoint := last.Fixture
	if generation.ID != "" {
		parent, ok := generation.Predecessor.FixtureCheckpoint()
		if !ok || !reflect.DeepEqual(parent.Cases, checkpoint.Cases) { return domain.RedBase{}, fmt.Errorf("%w: testcase identities changed across fixture generations", gate.ErrRefused) }
		checkpoint.Generation, checkpoint.Predecessor = generation.ID, parent.Receipt
	}
	checkpoint.Audits = audits
	checkpoint.Reports = map[string]string{}
	for _, folder := range []string{"fixture-baseline", "fixture-head"} {
		path := filepath.Join(data.Out, folder, "junit.xml")
		body, err := os.ReadFile(path)
		if err != nil { return domain.RedBase{}, fmt.Errorf("cannot archive fixture suite evidence: %w", err) }
		checkpoint.Reports[folder] = fmt.Sprintf("%x", sha256.Sum256(body))
	}
	proof.Repo = d.Repo
	body, err := json.Marshal(checkpoint)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot bind service fixture receipt: %w", err) }
	checkpoint.Receipt = fmt.Sprintf("%x", sha256.Sum256(body))
	archive, err := json.Marshal(struct { Proof domain.RedBase `json:"proof"`; Audits []json.RawMessage `json:"audits"` }{Proof: proof, Audits: bodies})
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot encode fixture evidence: %w", err) }
	current, err := g.target(ctx, d.Key, d.Repo)
	if err != nil { return domain.RedBase{}, err }
	if err:=ctx.Err(); err!=nil { return domain.RedBase{},fmt.Errorf("fixture acceptance stopped before finalization: %w",err) }
	if !t.run.FixtureCompletionMatches(current.run,domain.QAStepActive(ctx,d.Key)) { return domain.RedBase{}, fmt.Errorf("%w: fixture run changed during acceptance", gate.ErrRefused) }
	currentProof, err := g.previousProof(ctx, current.run, d.Repo)
	if err != nil { return domain.RedBase{}, err }
	if generation.ID == "" && currentProof.TestsSHA != "" { return domain.RedBase{}, fmt.Errorf("%w: fixture acceptance cannot replace a stored proof", gate.ErrRefused) }
	currentBinding, err := g.d.Checker.FixtureBinding(ctx, data)
	if err != nil { return domain.RedBase{}, err }
	if !reflect.DeepEqual(currentBinding, binding) { return domain.RedBase{}, fmt.Errorf("%w: fixture inputs changed before receipt storage", gate.ErrRefused) }
	auditData.run = current.run
	finalAudits, _, err := g.fixtureAudits(ctx, auditData)
	if err != nil { return domain.RedBase{}, err }
	if !reflect.DeepEqual(finalAudits, audits) { return domain.RedBase{}, fmt.Errorf("%w: native audit evidence changed before receipt storage", gate.ErrRefused) }
	if generation.ID != "" {
		if err := g.fixtureHistory(ctx, current.run, d.Repo, generation); err != nil { return domain.RedBase{}, err }
	}
	dir := filepath.Join(engine.RunFolder(t.run.WorktreeBase), "fixture-acceptance", d.Repo)
	if err := os.MkdirAll(dir, 0o700); err != nil { return domain.RedBase{}, fmt.Errorf("cannot create fixture archive: %w", err) }
	path:=filepath.Join(dir,fmt.Sprintf("%s.json",checkpoint.Receipt))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		info,err:=os.Lstat(path)
		if err!=nil { return domain.RedBase{},fmt.Errorf("cannot inspect existing immutable fixture archive: %w",err) }
		if !info.Mode().IsRegular() || info.Size()!=int64(len(archive)) { return domain.RedBase{},fmt.Errorf("%w: existing immutable fixture archive differs",gate.ErrRefused) }
		body,err:=os.ReadFile(path)
		if err!=nil { return domain.RedBase{},fmt.Errorf("cannot verify existing fixture archive: %w",err) }
		if !bytes.Equal(body,archive) { return domain.RedBase{},fmt.Errorf("%w: existing immutable fixture archive differs",gate.ErrRefused) }
	} else {
		if err!=nil { return domain.RedBase{},fmt.Errorf("cannot create immutable fixture archive: %w",err) }
		_,writeErr:=f.Write(archive)
		syncErr:=f.Sync()
		closeErr:=f.Close()
		if writeErr!=nil { return domain.RedBase{},fmt.Errorf("cannot archive fixture evidence: %w",writeErr) }
		if syncErr!=nil { return domain.RedBase{},fmt.Errorf("cannot sync fixture archive: %w",syncErr) }
		if closeErr!=nil { return domain.RedBase{},fmt.Errorf("cannot close fixture archive: %w",closeErr) }
	}
	if g.d.Guard!=nil { defer g.d.Guard.LockRun(d.Key)() }
	committing,err:=g.target(ctx,d.Key,d.Repo)
	if err!=nil { return domain.RedBase{},err }
	if err:=ctx.Err();err!=nil { return domain.RedBase{},fmt.Errorf("fixture acceptance stopped before storage: %w",err) }
	if !t.run.FixtureCompletionMatches(committing.run,domain.QAStepActive(ctx,d.Key)) { return domain.RedBase{},fmt.Errorf("%w: fixture run changed before acceptance storage",gate.ErrRefused) }
	current.run=committing.run
	if generation.ID != "" {
		generation.Stage, generation.Proof = "accepted", proof
		if _, err := g.d.Fixtures.Append(ctx, repository.AppendFixtureData{Run:current.run, Repo:d.Repo, Expected:generation.Revision, Next:generation, Now:g.d.Now()}); err != nil { return domain.RedBase{}, fmt.Errorf("cannot accept fixture generation: %w", err) }
	} else if err := g.d.Runs.SetRedBase(ctx, d.Key, proof, g.d.Now()); err != nil { return domain.RedBase{}, fmt.Errorf("cannot store service fixture receipt: %w", err) }
	return proof, nil
}

type fixtureAuditsData struct {
	after int64
	run domain.Run
	binding domain.FixtureBinding
	reports []string
}

func (g *Gate) fixtureAudits(ctx context.Context, d fixtureAuditsData) ([]domain.NativeAudit, []json.RawMessage, error) {
	if len(d.reports) != 2 { return nil, nil, fmt.Errorf("%w: two native audit reports are required", gate.ErrRefused) }
	if g.d.Audits == nil { return nil, nil, fmt.Errorf("%w: native audit verification is unavailable", gate.ErrRefused) }
	audits, err := g.d.Audits(ctx, transcript.AuditData{Run: d.run, Reports: d.reports, After:d.after})
	if err != nil { return nil, nil, fmt.Errorf("%w: native equivalence provenance: %w", gate.ErrRefused, err) }
	if len(audits) != 2 || audits[0].Child == "" || audits[1].Child == "" || audits[0].Child == audits[1].Child || audits[0].Coordinator != audits[1].Coordinator { return nil, nil, fmt.Errorf("%w: independent native QA and reviewer sessions are required", gate.ErrRefused) }
	var bodies []json.RawMessage
	for i, path := range d.reports {
		body, err := os.ReadFile(path)
		if err != nil { return nil, nil, fmt.Errorf("cannot read equivalence audit: %w", err) }
		if len(body) > 1<<20 || fmt.Sprintf("%x", sha256.Sum256(body)) != audits[i].ReportHash || audits[i].Report != path { return nil, nil, fmt.Errorf("%w: native audit content hash mismatch", gate.ErrRefused) }
		var audit domain.FixtureAudit
		if err := json.Unmarshal(body, &audit); err != nil { return nil, nil, fmt.Errorf("cannot decode equivalence audit: %w", err) }
		if audit.Verdict != "equivalent" || !reflect.DeepEqual(audit.Binding, d.binding) { return nil, nil, fmt.Errorf("%w: stale or negative equivalence audit binding", gate.ErrRefused) }
		for _, scope := range []map[string]string{audit.Assertions, audit.Expectations, audit.AfterFormerFailures} {
			if len(scope) != len(d.binding.Files) { return nil, nil, fmt.Errorf("%w: equivalence audit must cover every changed file", gate.ErrRefused) }
			for _, file := range d.binding.Files {
				if strings.TrimSpace(scope[file.Path]) == "" { return nil, nil, fmt.Errorf("%w: audit lacks assertion, expectation or post-failure equivalence evidence for %s", gate.ErrRefused, file.Path) }
			}
		}
		bodies = append(bodies, body)
	}
	return audits, bodies, nil
}
