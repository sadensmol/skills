package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
)

func (r *gateRun) runTests() (engine.Criteria, engine.QATests, error) {
	if r.d.Migration == nil { return loadRunTests(r.d.RunBase) }
	var criteria engine.Criteria
	var ownership engine.QATests
	if err := json.Unmarshal(r.d.Migration.Criteria, &criteria); err != nil { return criteria, ownership, fmt.Errorf("cannot decode migration criteria: %w", err) }
	if err := json.Unmarshal(r.d.Migration.Ownership, &ownership); err != nil { return criteria, ownership, fmt.Errorf("cannot decode migration ownership: %w", err) }
	for _, name := range ownership.AllOwnedFiles() {
		if filepath.IsAbs(name) || filepath.ToSlash(filepath.Clean(name)) != name || name == "." || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\:*?[\x00") {
			return criteria, ownership, fmt.Errorf("%w: unsafe migration evidence path", ErrRefused)
		}
	}
	return criteria, ownership, nil
}

type ProofMigrationData struct {
	RunData
	Binding domain.ProofMigrationBinding
	Predecessor domain.RedBase
	Proposal domain.ProofMigrationProposal
	Selected domain.RedBase
}

func CheckMigrationPredecessor(base string, proof domain.RedBase) error {
	criteria, ownership, err := loadRunTests(base)
	if err != nil { return fmt.Errorf("cannot read original migration obligations: %w", err) }
	problems := append(frozenTestProblems(criteria, proof.CriteriaTests), engine.QAOwnershipProblems(criteria, ownership)...)
	if len(problems) != 0 { return fmt.Errorf("%w: original migration obligations changed: %s", ErrRefused, strings.Join(problems, "; ")) }
	return nil
}

func migrationExecutionPolicy(overrides map[string]string) error {
	if _, custom := overrides["test"]; custom { return fmt.Errorf("%w: migration requires the full native test profile", ErrRefused) }
	for _, name := range []string{"GOFLAGS", "PYTEST_ADDOPTS", "NODE_OPTIONS"} {
		if strings.TrimSpace(os.Getenv(name)) != "" { return fmt.Errorf("%w: migration refuses inherited test options in %s", ErrRefused, name) }
	}
	return nil
}

func (g *Gate) RequireMigrationHead(ctx context.Context, d RunData) error {
	if d.Migration == nil || d.Red.TestsSHA == "" || d.Migration.SHA != d.Red.TestsSHA {
		return fmt.Errorf("%w: missing accepted ordinary migration evidence view", ErrRefused)
	}
	if err := migrationExecutionPolicy(d.Overrides); err != nil { return err }
	sha, err := refuseUnlessAt(ctx, d.Checkout, d.SHA)
	if err != nil { return fmt.Errorf("cannot bind migration current head: %w", err) }
	if _, err := git(ctx, d.Checkout, "merge-base", "--is-ancestor", "--end-of-options", d.Red.TestsSHA, sha); err != nil {
		return fmt.Errorf("%w: head lost its accepted successor proof: %w", ErrRefused, err)
	}
	r := &gateRun{d: d, sha: sha}
	_, ownership, err := r.runTests()
	if err != nil { return err }
	changed, err := changedQAFiles(ctx, d.Checkout, d.Red.TestsSHA, sha, append(slices.Clone(ownership.Files), ownership.SupplementaryFiles...))
	if err != nil { return fmt.Errorf("cannot recheck accepted migration inputs: %w", err) }
	if len(changed) > 0 { return fmt.Errorf("%w: accepted migration tests or helpers changed; fresh proof required: %s", ErrRefused, strings.Join(changed, ", ")) }
	for _, test := range append(slices.Clone(ownership.Tests), ownership.SupplementaryTests...) {
		if err := verifyOwnedTestUnchanged(ctx, d.Checkout, d.Red.TestsSHA, sha, test.File, test.Name); err != nil {
			return fmt.Errorf("%w: accepted migration test or execution envelope changed: %w", ErrRefused, err)
		}
	}
	files, err := gitRaw(ctx, d.Checkout, "diff", "--name-only", "-z", "--no-renames", "--end-of-options", d.Red.TestsSHA, sha, "--")
	if err != nil { return fmt.Errorf("cannot recheck migration test configuration: %w", err) }
	for _, file := range splitZ(files) {
		name := strings.ToLower(filepath.Base(file))
		if name == "package.json" || name == "package-lock.json" || name == "go.mod" || name == "go.sum" || name == "makefile" ||
			name == ".gitignore" || name == "pyproject.toml" || strings.HasPrefix(name, "tsconfig") || strings.HasPrefix(name, "jsconfig") || strings.Contains(name, ".config.") {
			return fmt.Errorf("%w: test configuration changed after accepted migration proof", ErrRefused)
		}
	}
	return nil
}

func (g *Gate) ProveMigration(ctx context.Context, d ProofMigrationData) (domain.RedBase, error) {
	if err := migrationExecutionPolicy(d.Overrides); err != nil { return domain.RedBase{}, err }
	sha, err := refuseUnlessAt(ctx, d.Checkout, d.SHA)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot start migration proof: %w", err) }
	d.Migration = &d.Proposal
	r := &gateRun{d: d.RunData, sha: sha}
	criteria, ownership, err := r.runTests()
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot select migration evidence: %w", err) }
	tracked, err := trackedFiles(ctx, d.Checkout, sha)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot list migration candidate: %w", err) }
	whole, inputs, claims := redTests(criteria, ownership, tracked)
	if err := validateMigrationObligations(d, criteria, claims); err != nil { return domain.RedBase{}, err }
	if d.Selected.TestsSHA != "" {
		if problems := droppedFromProof(d.Selected, whole, claims); len(problems) > 0 {
			return domain.RedBase{}, fmt.Errorf("%w: ordinary continuation keeps accepted successor identities and obligations: %s", ErrRefused, strings.Join(problems, "; "))
		}
	}
	if problems := engine.QAOwnershipProblems(criteria, ownership); len(problems) > 0 {
		return domain.RedBase{}, fmt.Errorf("%w: migration ownership: %s", ErrRefused, strings.Join(problems, "; "))
	}
	if err := verifyOwnedTestsExtractable(ctx, d.Checkout, sha, claims); err != nil { return domain.RedBase{}, fmt.Errorf("cannot extract successor tests: %w", err) }
	for _, file := range ownership.AllOwnedFiles() {
		if _, ok := trackedPath(tracked, file); !ok { return domain.RedBase{}, fmt.Errorf("%w: successor file is missing: %s", ErrRefused, file) }
	}
	for _, cr := range criteria.Criteria {
		for _, test := range cr.Tests {
			if test.Proof == "fixture" { return domain.RedBase{}, fmt.Errorf("%w: ordinary migration cannot select fixture proof", ErrRefused) }
		}
	}
	boxCtx, cancel := context.WithTimeout(ctx, g.d.Timeout)
	defer cancel()
	trees, err := newScratch(d.Checkout)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot create migration proof trees: %w", err) }
	defer trees.remove(ctx)
	out, err := emptyFolder(d.Out)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot allocate migration reports: %w", err) }
	ids := junitNames(claims)
	assertions := assertionSelection(claims)
	bases := []string{d.Binding.Incoming}
	if d.Predecessor.BaseSHA != d.Binding.Incoming { bases = append(bases, d.Predecessor.BaseSHA) }
	base := ""
	var detected Detected
	var lastError error
	var attempts []struct { Base string; Error string }
	for i, candidate := range bases {
		if err := boxCtx.Err(); err != nil { return domain.RedBase{}, fmt.Errorf("migration baseline proof stopped: %w", err) }
		_, attemptErr := redBase(boxCtx, d.Checkout, sha, candidate)
		if attemptErr == nil {
			name := fmt.Sprintf("migration-red-%d", i)
			var results junitResults
			detected, results, attemptErr = g.redRun(boxCtx, trees, redRunData{name: name, parent: candidate, sha: sha, files: inputs, assertions: assertions,
				overrides: d.Overrides, out: filepath.Join(out, fmt.Sprintf("baseline-%d", i))})
			if attemptErr == nil {
				if problems := notRed(ids, results); len(problems) > 0 { attemptErr = fmt.Errorf("%w: %s", ErrNotRed, strings.Join(problems, "; ")) }
			}
			if attemptErr == nil {
				dirs, err := testDirs(filepath.Join(trees.dir, name), filepath.Join(out, fmt.Sprintf("baseline-%d", i), "compile"), d.Overrides, inputs)
				if err != nil {
					attemptErr = err
				} else if err := os.MkdirAll(dirs.Out, 0o755); err != nil {
					attemptErr = fmt.Errorf("cannot create migration baseline validation logs: %w", err)
				} else {
					attemptErr = detected.Profile.Validate(boxCtx, dirs)
				}
			}
		}
		record := struct { Base string; Error string }{Base: candidate}
		if attemptErr != nil { record.Error, lastError = attemptErr.Error(), attemptErr }
		attempts = append(attempts, record)
		if attemptErr == nil { base = candidate; break }
	}
	attemptBody, err := json.Marshal(attempts)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot preserve pinned baseline attempts: %w", err) }
	if err := os.WriteFile(filepath.Join(out, "baselines.json"), attemptBody, 0o600); err != nil { return domain.RedBase{}, fmt.Errorf("cannot record pinned baseline attempts: %w", err) }
	if base == "" { return domain.RedBase{}, fmt.Errorf("no existing pinned pre-implementation baseline built and proved the selected assertions: %w", lastError) }
	if problems := engine.ValidateCriteria(criteria, detected.Language); len(problems) > 0 {
		return domain.RedBase{}, fmt.Errorf("%w: migration criteria: %s", ErrRefused, strings.Join(problems, "; "))
	}
	if _, err := g.proveRetained(boxCtx, trees, retainedData{checkout: d.Checkout, sha: sha, parent: d.Binding.Incoming, previousBase: d.Binding.Incoming,
		previous: d.Selected.CriteriaTests, tests: claims, overrides: d.Overrides, out: out}); err != nil {
		return domain.RedBase{}, fmt.Errorf("cannot independently prove retained migration cases: %w", err)
	}
	head, err := trees.add(boxCtx, "migration-head", sha)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot check migration head: %w", err) }
	headFiles, err := r.qaFiles(boxCtx)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot select the ordinary migration suite folder: %w", err) }
	dirs, err := testDirs(head, filepath.Join(out, "head"), d.Overrides, headFiles)
	if err != nil { return domain.RedBase{}, fmt.Errorf("cannot find migration head suite: %w", err) }
	headProfile, run, green, err := g.testRun(boxCtx, dirs, d.Overrides)
	if err != nil { return domain.RedBase{}, fmt.Errorf("migration head typecheck or suite did not run: %w", err) }
	if err := headProfile.Profile.Validate(boxCtx, dirs); err != nil { return domain.RedBase{}, fmt.Errorf("unfiltered migration head typecheck failed: %w", err) }
	if check := testsPassCheck(run.ExitCode, green); check.Status != domain.CheckPass {
		return domain.RedBase{}, fmt.Errorf("%w: migration head: %s", ErrRefused, check.Detail)
	}
	for _, claim := range claims {
		if claim.Requirement != "" { continue }
		outcome, found := green.outcomeOf(claim.JUnitName)
		if !found || outcome != outcomePassed { return domain.RedBase{}, fmt.Errorf("%w: migration successor %s is not passing", ErrRefused, claim.JUnitName) }
	}
	if err := ctx.Err(); err != nil { return domain.RedBase{}, fmt.Errorf("migration proof stopped: %w", err) }
	return domain.RedBase{Repo: d.Predecessor.Repo, BaseSHA: base, TestsSHA: sha, TestIDs: ids, QAFiles: whole, CriteriaTests: claims,
		ReProofs: []string{fmt.Sprintf("ordinary-proof migration %s: fresh successor proof; original proof remains immutable", d.Proposal.Generation)}}, nil
}

func validateMigrationObligations(d ProofMigrationData, criteria engine.Criteria, claims []domain.CriterionTest) error {
	old, _, err := loadRunTests(d.RunBase)
	if err != nil { return fmt.Errorf("cannot read original obligations: %w", err) }
	if len(criteria.Criteria) != len(old.Criteria) || len(d.Proposal.Carryover) != len(d.Predecessor.CriteriaTests) {
		return fmt.Errorf("%w: migration must account for every original criterion and proof claim", ErrRefused)
	}
	for _, before := range old.Criteria {
		index := slices.IndexFunc(criteria.Criteria, func(after engine.Criterion) bool { return after.ID == before.ID })
		if index < 0 { return fmt.Errorf("%w: migration dropped criterion %s", ErrRefused, before.ID) }
		after := criteria.Criteria[index]
		if after.Text != before.Text || after.HasInputs != before.HasInputs || after.Manual != before.Manual || !reflect.DeepEqual(after.ManualCases, before.ManualCases) {
			return fmt.Errorf("%w: migration changed an input or manual obligation", ErrRefused)
		}
		if before.Pending != "" && after.Pending != before.Pending {
			if after.Pending != "" || !slices.ContainsFunc(claims, func(claim domain.CriterionTest) bool {
				return claim.CriterionID == before.ID && claim.Requirement == "" && claim.Proof != "retained" && claim.Proof != "fixture"
			}) { return fmt.Errorf("%w: pending integration requires its own real assertion-red successor", ErrRefused) }
		}
	}
	seen := map[int]bool{}
	covered := map[int]bool{}
	for _, carry := range d.Proposal.Carryover {
		index := slices.IndexFunc(d.Predecessor.CriteriaTests, func(old domain.CriterionTest) bool { return reflect.DeepEqual(old, carry.Original) })
		if index < 0 || seen[index] || strings.TrimSpace(carry.Rationale) == "" || len(carry.Successors) == 0 {
			return fmt.Errorf("%w: migration carryover is missing, duplicated or changes an original identity", ErrRefused)
		}
		seen[index] = true
		for _, next := range carry.Successors {
			found := slices.IndexFunc(claims, func(claim domain.CriterionTest) bool { return sameCriterionTest(claim, next) && claim.Requirement == next.Requirement })
			if found < 0 || next.CriterionID != carry.Original.CriterionID || carry.Original.HasInputs && !next.HasInputs {
				return fmt.Errorf("%w: migration successor does not prove the same criterion obligation", ErrRefused)
			}
			covered[found] = true
			previous := carry.Original
			for _, before := range old.Criteria {
				if before.ID != previous.CriterionID { continue }
				for _, originalRef := range before.Tests {
					if originalRef.ID != previous.ID { continue }
					for _, after := range criteria.Criteria {
						if after.ID != next.CriterionID { continue }
						for _, successorRef := range after.Tests {
							if successorRef.ID == next.ID && (successorRef.Level != originalRef.Level || successorRef.Kind != originalRef.Kind) {
								return fmt.Errorf("%w: migration changed the level or adversarial kind of an original obligation", ErrRefused)
							}
						}
					}
				}
			}
			if previous.Requirement != "" {
				if !keepsRequirement(previous, []domain.CriterionTest{claims[found]}) { return fmt.Errorf("%w: migration dropped manual or pending evidence", ErrRefused) }
			} else if next.Requirement != "" || (previous.Proof == "retained") != (next.Proof == "retained") || next.Proof == "fixture" {
				return fmt.Errorf("%w: migration cannot downgrade or change proof classes", ErrRefused)
			}
		}
	}
	if len(covered) != len(claims) { return fmt.Errorf("%w: successor evidence has no original obligation mapping", ErrRefused) }
	return nil
}
