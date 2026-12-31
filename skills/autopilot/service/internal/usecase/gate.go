package usecase

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/transcript"
)

const qaPhase = "qa"

// IGateRuns is the part of the run store that the red proof and the gate use.
type IGateRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	SetRedBase(ctx context.Context, key domain.IssueKey, red domain.RedBase, now time.Time) error
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
}

type IVerdicts interface {
	IVerdictHistory
	Save(ctx context.Context, verdict domain.Verdict, now time.Time) error
}

type IProofMigrations interface {
	Latest(context.Context, domain.IssueKey, string) (domain.ProofMigrationGeneration, error)
	Append(context.Context, repository.AppendProofMigrationData) (domain.ProofMigrationGeneration, error)
}

type GateData struct {
	Migrations IProofMigrations
	MigrationAudits func(context.Context, transcript.ProofMigrationAuditsData) ([]domain.NativeAudit, error)
	MigrationApproval func(context.Context, transcript.ProofMigrationApprovalData) (domain.NativeAudit, error)
	OwnerAsks interface { Find(context.Context, domain.AskID) (domain.Ask, error) }
	Fixtures *repository.Fixture
	FixtureGit *git.Git
	Review func(context.Context, transcript.ReviewData) (domain.NativeAudit, error)
	Guard IRunGuard
	Audits func(context.Context, transcript.AuditData) ([]domain.NativeAudit, error)
	Registry config.Registry
	Runs     IGateRuns
	Verdicts IVerdicts
	Checker  *gate.Gate
	Now      func() time.Time
}

// Gate proves QA's tests red and runs the hard gate for one repo of a run, in that repo's run worktree.
type Gate struct {
	d    GateData
	mu   sync.Mutex
	busy map[string]bool
}

func NewGate(d GateData) *Gate {
	return &Gate{d: d, busy: map[string]bool{}}
}

// gateTarget is one repo of a run, resolved from the store and the registry.
type gateTarget struct {
	run      domain.Run
	repo     config.Repo
	checkout string
	others   []string
}

// Red proves QA's tests at sha red on its first parent and stores the proof.
func (g *Gate) Red(ctx context.Context, key domain.IssueKey, repo, sha string) (domain.RedBase, error) {
	t, err := g.target(ctx, key, repo)
	if err != nil {
		return domain.RedBase{}, err
	}
	release, err := g.claim(key, repo)
	if err != nil {
		return domain.RedBase{}, err
	}
	defer release()
	repos, err := g.d.Runs.Repos(ctx, key)
	if err != nil { return domain.RedBase{}, err }
	for _, r := range repos {
		if r.Repo != repo { continue }
		if r.Fixture != nil || r.Migration != nil { return domain.RedBase{}, fmt.Errorf("%w: selected evidence generations require their explicit acceptance command", gate.ErrRefused) }
	}
	previous, err := g.previousProof(ctx, t.run, repo)
	if err != nil {
		return domain.RedBase{}, err
	}
	result, err := g.d.Checker.Red(ctx, gate.RedData{
		Checkout: t.checkout, SHA: sha, Previous: previous, DefaultBranch: t.repo.DefaultBranch, RunBase: t.run.WorktreeBase,
		Overrides: t.repo.ProfileOverrides, Out: filepath.Join(engine.RunFolder(t.run.WorktreeBase), "red", repo),
	})
	if err != nil {
		return domain.RedBase{}, fmt.Errorf("cannot prove red for %s in run %s: %w", repo, key, err)
	}
	red := result.Proof
	if previous.TestsSHA != "" && t.run.Phase != qaPhase && !red.ManualOnly() {
		return domain.RedBase{}, fmt.Errorf("%w: new automated evidence after a manual-only checkpoint requires phase QA", gate.ErrRefused)
	}
	red.Repo = repo
	if previous.TestsSHA != "" {
		changed := "none"
		if len(result.ChangedQAFiles) > 0 {
			changed = strings.Join(result.ChangedQAFiles, ", ")
		}
		reProof := fmt.Sprintf("%s: red re-proven at %s on base %s; QA test files changed since %s: %s",
			repo, red.TestsSHA, red.BaseSHA, previous.TestsSHA, changed)
		if previous.ManualOnly() && red.ManualOnly() {
			reProof = fmt.Sprintf("%s: manual-only acceptance checkpoint refreshed at %s from %s; no automated red proof", repo, red.TestsSHA, previous.TestsSHA)
		}
		if red.BaseSHA != previous.BaseSHA {
			reProof = fmt.Sprintf("%s: red re-proven at %s on base %s, the merged %s, after the base %s; QA test files changed since %s: %s",
				repo, red.TestsSHA, red.BaseSHA, t.repo.DefaultBranch, previous.BaseSHA, previous.TestsSHA, changed)
		}
		if result.Kept {
			reProof = fmt.Sprintf("%s: red proof of %s kept at %s: after the merge of %s some test packages build on no red base: the tests that build are red again, the others only adapt to the merged API, add no red test and keep the proof; QA test files changed since %s: %s",
				repo, previous.TestsSHA, red.TestsSHA, t.repo.DefaultBranch, previous.TestsSHA, changed)
		}
		if len(red.UpstreamTestIDs) > 0 {
			reProof = fmt.Sprintf("%s; stored red tests satisfied by the merged %s commit %s: %s",
				reProof, t.repo.DefaultBranch, red.UpstreamSHA, strings.Join(red.UpstreamTestIDs, ", "))
		}
		red.ReProofs = append(append([]string(nil), previous.ReProofs...), reProof)
	}
	if err := g.d.Runs.SetRedBase(ctx, key, red, g.d.Now()); err != nil {
		return domain.RedBase{}, err
	}
	return red, nil
}

// Run runs the gate on sha and stores the verdict for that SHA.
func (g *Gate) Run(ctx context.Context, key domain.IssueKey, repo, sha string) (domain.Verdict, error) {
	t, err := g.target(ctx, key, repo)
	if err != nil {
		return domain.Verdict{}, err
	}
	release, err := g.claim(key, repo)
	if err != nil {
		return domain.Verdict{}, err
	}
	defer release()
	repos, err := g.d.Runs.Repos(ctx, key)
	if err != nil {
		return domain.Verdict{}, err
	}
	var red domain.RedBase
	var generation domain.FixtureGeneration
	var stored domain.RunRepo
	for _, r := range repos {
		if r.Repo == repo {
			if r.Migration != nil { return g.migrationGate(ctx, t, *r.Migration, sha) }
			stored = r
			red = redProof(r)
			if r.Fixture != nil {
				generation = *r.Fixture
				if generation.Stage != "accepted" && generation.Stage != "gated" { return domain.Verdict{}, fmt.Errorf("%w: generation requires fresh acceptance before its gate", gate.ErrRefused) }
				if _, _, err := g.fixtureGeneration(ctx, key, repo, generation.ID); err != nil { return domain.Verdict{}, err }
			}
		}
	}
	if stored.Fixture == nil {
		if verdict, light, err := g.mergeGate(ctx, t, stored, sha); light || err != nil {
			return verdict, err
		}
	}
	policySeal, err := g.scopeGateSeal(ctx, t, red)
	if err != nil { return domain.Verdict{}, err }
	for _, claim := range red.CriteriaTests {
		if claim.Fixture == nil { continue }
		checkpoint := claim.Fixture
		var reports []string
		for _, audit := range checkpoint.Audits { reports = append(reports, audit.Report) }
		audits, _, err := g.fixtureAudits(ctx, fixtureAuditsData{run: t.run, binding: checkpoint.Binding, reports: reports, after:generation.Rejection.CompletedAt})
		if err != nil { return domain.Verdict{}, err }
		if !reflect.DeepEqual(audits, checkpoint.Audits) { return domain.Verdict{}, fmt.Errorf("%w: fixture native audits changed after acceptance", gate.ErrRefused) }
	}
	out := filepath.Join(engine.RunFolder(t.run.WorktreeBase), "gate", repo)
	if generation.ID != "" { out = filepath.Join(out, "generations", generation.ID, fmt.Sprintf("attempt-%d", generation.Revision)) }
	result, err := g.d.Checker.Run(ctx, gate.RunData{
		Checkout: t.checkout, SHA: sha, RunBase: t.run.WorktreeBase, DefaultBranch: t.repo.DefaultBranch,
		Overrides: t.repo.ProfileOverrides, ManualQA: t.repo.Test.Enabled(), Red: red, OtherCheckouts: t.others,
		Out: out,
	})
	if err != nil {
		return domain.Verdict{}, fmt.Errorf("cannot run the gate for %s in run %s: %w", repo, key, err)
	}
	for _, claim := range red.CriteriaTests {
		if claim.Fixture == nil { continue }
		checkpoint := claim.Fixture
		var reports []string
		for _, audit := range checkpoint.Audits { reports = append(reports, audit.Report) }
		audits, _, err := g.fixtureAudits(ctx, fixtureAuditsData{run: t.run, binding: checkpoint.Binding, reports: reports, after:generation.Rejection.CompletedAt})
		if err != nil { return domain.Verdict{}, err }
		if !reflect.DeepEqual(audits, checkpoint.Audits) { return domain.Verdict{}, fmt.Errorf("%w: native audits changed during the gate", gate.ErrRefused) }
		binding, err := g.d.Checker.FixtureBinding(ctx, gate.FixtureData{RedData: gate.RedData{Checkout: t.checkout, SHA: sha, RunBase: t.run.WorktreeBase, DefaultBranch: t.repo.DefaultBranch, Overrides: t.repo.ProfileOverrides}, Before: checkpoint.Binding.Before, Generation:checkpoint.Generation})
		if err != nil { return domain.Verdict{}, err }
		if !reflect.DeepEqual(binding, checkpoint.Binding) { return domain.Verdict{}, fmt.Errorf("%w: fixture inputs changed during the gate", gate.ErrRefused) }
	}
	currentPolicySeal, err := g.scopeGateSeal(ctx, t, red)
	if err != nil { return domain.Verdict{}, err }
	if currentPolicySeal != policySeal { return domain.Verdict{}, fmt.Errorf("%w: corrected policy changed during the gate", gate.ErrRefused) }
	now := g.d.Now()
	verdict := domain.Verdict{
		IssueKey: key, Repo: repo, SHA: result.SHA, Checks: result.Checks, Manual: result.Manual, RedReProofs: red.ReProofs, CreatedAt: now,
	}
	if err := g.d.Verdicts.Save(ctx, verdict, now); err != nil {
		return domain.Verdict{}, err
	}
	if generation.ID != "" {
		if err := g.fixtureHistory(ctx, t.run, repo, generation); err != nil { return domain.Verdict{}, err }
		if g.d.Guard!=nil { defer g.d.Guard.LockRun(key)() }
		current,err:=g.target(ctx,key,repo)
		if err!=nil { return domain.Verdict{},err }
		if err:=ctx.Err();err!=nil { return domain.Verdict{},fmt.Errorf("fixture gate stopped before storage: %w",err) }
		if !t.run.FixtureCompletionMatches(current.run,domain.QAStepActive(ctx,key)) { return domain.Verdict{},fmt.Errorf("%w: fixture run changed before gate storage",gate.ErrRefused) }
		generation.Stage, generation.Gate = "gated", verdict
		if _, err := g.d.Fixtures.Append(ctx, repository.AppendFixtureData{Run:current.run, Repo:repo, Expected:generation.Revision, Next:generation, Now:now}); err != nil { return domain.Verdict{}, fmt.Errorf("cannot store fixture generation gate: %w", err) }
	}
	return verdict, nil
}

// automated re-proofs require QA; planning may only refresh an existing manual-only checkpoint.
func (g *Gate) previousProof(ctx context.Context, run domain.Run, repo string) (domain.RedBase, error) {
	repos, err := g.d.Runs.Repos(ctx, run.IssueKey)
	if err != nil {
		return domain.RedBase{}, err
	}
	for _, r := range repos {
		if r.Repo != repo || r.RedTestsSHA == "" {
			continue
		}
		previous := redProof(r)
		if run.Phase != qaPhase && !(run.Phase == "planning" && previous.ManualOnly()) {
			return domain.RedBase{}, fmt.Errorf("%w: %s in run %s already has a red proof at %s; red runs again only when the run is back in QA",
				gate.ErrRefused, repo, run.IssueKey, r.RedTestsSHA)
		}
		return previous, nil
	}
	return domain.RedBase{}, nil
}

func redProof(r domain.RunRepo) domain.RedBase {
	return domain.RedBase{
		Repo: r.Repo, BaseSHA: r.RedBaseSHA, TestsSHA: r.RedTestsSHA, TestIDs: r.RedTestIDs,
		QAFiles: r.RedQAFiles, CriteriaTests: r.RedCriteriaTests, ReProofs: r.RedReProofs,
		UpstreamSHA: r.RedUpstreamSHA, UpstreamTestIDs: r.RedUpstreamTestIDs,
	}
}

func (g *Gate) target(ctx context.Context, key domain.IssueKey, repo string) (gateTarget, error) {
	run, err := g.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return gateTarget{}, fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return gateTarget{}, fmt.Errorf("run %s has ended", key)
	}
	if run.WorktreeBase == "" {
		return gateTarget{}, fmt.Errorf("run %s has no worktrees yet", key)
	}
	p, err := runProject(g.d.Registry, run)
	if err != nil {
		return gateTarget{}, err
	}
	t := gateTarget{run: run}
	found := false
	for _, r := range p.Repos {
		if r.Name == repo {
			t.repo, found = r, true
			t.checkout = filepath.Join(run.WorktreeBase, r.Name)
			continue
		}
		t.others = append(t.others, filepath.Join(run.WorktreeBase, r.Name))
	}
	if !found {
		return gateTarget{}, fmt.Errorf("%q is not a repo of product %s", repo, run.Product)
	}
	return t, nil
}

// claim marks a repo of a run busy until release runs; a second red or gate on it meanwhile is refused, as both
// write the same report folder.
func (g *Gate) claim(key domain.IssueKey, repo string) (func(), error) {
	name := fmt.Sprintf("%s/%s", key, repo)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy[name] {
		return nil, fmt.Errorf("%w: a red proof or gate of %s in run %s is already running", gate.ErrRefused, repo, key)
	}
	g.busy[name] = true
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.busy, name)
	}, nil
}
