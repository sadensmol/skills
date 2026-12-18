package gate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
)

type FixtureData struct {
	RedData
	Before string
	Generation string
}

func (g *Gate) FixtureBinding(ctx context.Context, d FixtureData) (domain.FixtureBinding, error) {
	sha, err := refuseUnlessAt(ctx, d.Checkout, d.SHA)
	if err != nil { return domain.FixtureBinding{}, err }
	if d.Previous.TestsSHA != "" { return domain.FixtureBinding{}, fmt.Errorf("%w: fixture acceptance cannot replace any stored proof", ErrRefused) }
	if _, custom := d.Overrides["test"]; custom { return domain.FixtureBinding{}, fmt.Errorf("%w: fixture acceptance requires the full native test profile without a command override", ErrRefused) }
	for _, name := range []string{"GOFLAGS", "PYTEST_ADDOPTS", "NODE_OPTIONS"} {
		if strings.TrimSpace(os.Getenv(name)) != "" { return domain.FixtureBinding{}, fmt.Errorf("%w: fixture acceptance refuses inherited test options in %s", ErrRefused, name) }
	}
	baseline, err := fetchDefault(ctx, d.Checkout, d.DefaultBranch)
	if err != nil { return domain.FixtureBinding{}, err }
	if baseline != d.Before { return domain.FixtureBinding{}, fmt.Errorf("%w: fixture baseline must be the exact pinned current default-branch commit", ErrRefused) }
	parents, err := git(ctx, d.Checkout, "rev-list", "--parents", "-n", "1", "--end-of-options", sha)
	if err != nil { return domain.FixtureBinding{}, err }
	if !slices.Equal(strings.Fields(parents), []string{sha, baseline}) { return domain.FixtureBinding{}, fmt.Errorf("%w: fixture maintenance must be one commit directly on its pinned baseline", ErrRefused) }
	criteria, qa, err := loadRunTests(d.RunBase)
	if err != nil { return domain.FixtureBinding{}, err }
	if len(qa.Files) != 0 || len(qa.SupplementaryFiles) == 0 || len(qa.Tests) != 0 || len(qa.SupplementaryTests) != 0 { return domain.FixtureBinding{}, fmt.Errorf("%w: fixture acceptance requires supplementary QA ownership and no protected red inputs", ErrRefused) }
	dirs, err := testDirs(d.Checkout, "", d.Overrides, qa.SupplementaryFiles)
	if err != nil { return domain.FixtureBinding{}, err }
	det, err := g.d.Detect(dirs.Repo, d.Overrides)
	if err != nil { return domain.FixtureBinding{}, fmt.Errorf("cannot detect fixture profile: %w", err) }
	problems := append(engine.ValidateCriteria(criteria, det.Language), engine.QAOwnershipProblems(criteria, qa)...)
	for _, cr := range criteria.Criteria {
		happy := false
		if cr.Manual != "" || len(cr.ManualCases) > 0 || cr.Pending != "" || len(cr.Tests) == 0 { problems = append(problems, "fixture acceptance cannot waive manual, pending or missing automated requirements") }
		for _, test := range cr.Tests {
			if test.Proof != "fixture" { problems = append(problems, "fixture acceptance requires explicit fixture references, never red or retained substitution") }
			happy = happy || test.Kind == engine.KindHappy
		}
		if !happy { problems = append(problems, "fixture criteria require happy coverage") }
	}
	if len(problems) != 0 { return domain.FixtureBinding{}, fmt.Errorf("%w: %s", ErrRefused, strings.Join(problems, "; ")) }
	for _, path := range qa.SupplementaryFiles {
		if !fixturePath(path) { return domain.FixtureBinding{}, fmt.Errorf("%w: fixture ownership contains a non-QA or protected configuration path: %s", ErrRefused, path) }
		rel, err := filepath.Rel(dirs.Repo, filepath.Join(d.Checkout, path))
		if err != nil || rel == ".." || strings.HasPrefix(rel, fmt.Sprintf("..%s", string(filepath.Separator))) { return domain.FixtureBinding{}, fmt.Errorf("%w: owned fixture sits outside the full suite folder: %s", ErrRefused, path) }
		for _, rev := range []string{baseline, sha} {
			entry, err := git(ctx, d.Checkout, "ls-tree", "--end-of-options", rev, "--", path)
			if err != nil { return domain.FixtureBinding{}, err }
			meta, actual, ok := strings.Cut(entry, "\t")
			fields := strings.Fields(meta)
			if !ok || actual != path || len(fields) != 3 || fields[1] != "blob" || fields[0] != "100644" { return domain.FixtureBinding{}, fmt.Errorf("%w: QA ownership must name existing regular non-executable files on both revisions: %s", ErrRefused, path) }
		}
	}
	raw, err := gitRaw(ctx, d.Checkout, "diff", "--name-only", "-z", "--no-renames", "--end-of-options", baseline, sha)
	if err != nil { return domain.FixtureBinding{}, err }
	changed := splitZ(raw)
	if len(changed) == 0 { return domain.FixtureBinding{}, fmt.Errorf("%w: fixture migration has no changed QA files", ErrRefused) }
	criteriaBody, err := os.ReadFile(filepath.Join(engine.RunFolder(d.RunBase), criteriaFile))
	if err != nil { return domain.FixtureBinding{}, fmt.Errorf("cannot bind fixture criteria: %w", err) }
	qaBody, err := os.ReadFile(filepath.Join(engine.RunFolder(d.RunBase), "qa-tests.json"))
	if err != nil { return domain.FixtureBinding{}, fmt.Errorf("cannot bind fixture ownership: %w", err) }
	binding := domain.FixtureBinding{Before: baseline, After: sha, CriteriaHash: fmt.Sprintf("%x", sha256.Sum256(criteriaBody)), OwnershipHash: fmt.Sprintf("%x", sha256.Sum256(qaBody))}
	binding.Generation = d.Generation
	slices.Sort(changed)
	for _, path := range changed {
		if !slices.Contains(qa.SupplementaryFiles, path) { return domain.FixtureBinding{}, fmt.Errorf("%w: product or unowned file changed: %s", ErrRefused, path) }
		before, err := git(ctx, d.Checkout, "rev-parse", "--verify", "--end-of-options", fmt.Sprintf("%s:%s", baseline, path))
		if err != nil { return domain.FixtureBinding{}, err }
		after, err := git(ctx, d.Checkout, "rev-parse", "--verify", "--end-of-options", fmt.Sprintf("%s:%s", sha, path))
		if err != nil { return domain.FixtureBinding{}, err }
		binding.Files = append(binding.Files, domain.FixtureFile{Path: path, BeforeBlob: before, AfterBlob: after})
	}
	return binding, nil
}

func fixturePath(path string) bool {
	base := filepath.Base(path)
	if strings.Contains(path, "\\") || strings.Contains(path, "..") || filepath.IsAbs(path) || strings.HasPrefix(path, "-") { return false }
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || strings.HasPrefix(segment, ".") || segment == "node_modules" || segment == "vendor" { return false }
	}
	for _, config := range []string{"package.json", "package-lock.json", "go.mod", "go.sum", "pyproject.toml", "setup.py", "setup.cfg", "pytest.ini", "Makefile", "tox.ini"} {
		if strings.EqualFold(base, config) { return false }
	}
	if strings.Contains(base, ".config.") || strings.HasPrefix(base, "requirements") { return false }
	if base == "conftest.py" || strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") { return true }
	dirs := strings.Split(filepath.ToSlash(filepath.Dir(path)), "/")
	for i, segment := range dirs {
		if segment == "tests" || segment == "test" || segment == "__tests__" { return true }
		if segment == "qa" && i > 0 && dirs[i-1] == "src" { return true }
	}
	return false
}

func (g *Gate) AcceptFixture(ctx context.Context, d FixtureData) (domain.RedBase, error) {
	binding, err := g.FixtureBinding(ctx, d)
	if err != nil { return domain.RedBase{}, err }
	out, err := emptyFolder(d.Out)
	if err != nil { return domain.RedBase{}, err }
	criteria, qa, err := loadRunTests(d.RunBase)
	if err != nil { return domain.RedBase{}, err }
	trees, err := newScratch(d.Checkout)
	if err != nil { return domain.RedBase{}, err }
	defer trees.remove(ctx)
	box, cancel := context.WithTimeout(ctx, g.d.Timeout)
	defer cancel()
	var baseline junitResults
	for i, rev := range []string{binding.Before, binding.After} {
		name := []string{"fixture-baseline", "fixture-head"}[i]
		tree, err := trees.add(box, name, rev)
		if err != nil { return domain.RedBase{}, err }
		dirs, err := testDirs(tree, filepath.Join(out, name), d.Overrides, qa.SupplementaryFiles)
		if err != nil { return domain.RedBase{}, err }
		det, run, results, err := g.testRun(box, dirs, d.Overrides)
		if err != nil { return domain.RedBase{}, err }
		if _, err := git(box, tree, "diff", "--exit-code", "HEAD", "--"); err != nil { return domain.RedBase{}, fmt.Errorf("%w: suite altered tracked fixture inputs: %w", ErrRefused, err) }
		if problems := engine.ValidateCriteria(criteria, det.Language); len(problems) != 0 { return domain.RedBase{}, fmt.Errorf("%w: %s", ErrRefused, strings.Join(problems, "; ")) }
		if run.ExitCode != 0 || results.ran == 0 || len(results.with(outcomeFailed, outcomeErrored, outcomeSkipped)) != 0 { return domain.RedBase{}, fmt.Errorf("%w: full %s suite must be green without skips", ErrRefused, name) }
		if markers, err := addedSkipMarkers(box, d.Checkout, binding.Before, binding.After, det.SkipMarkers); err != nil { return domain.RedBase{}, err } else if len(markers) > 0 { return domain.RedBase{}, fmt.Errorf("%w: fixture migration adds skip markers", ErrRefused) }
		for _, cr := range criteria.Criteria {
			for _, test := range cr.Tests {
				if result, ok := results.outcomeOf(test.JUnitName); !ok || result != outcomePassed { return domain.RedBase{}, fmt.Errorf("%w: fixture criterion testcase missing or not green on %s: %s", ErrRefused, name, test.JUnitName) }
			}
		}
		if i == 0 { baseline = results } else if !reflect.DeepEqual(baseline.counts, results.counts) { return domain.RedBase{}, fmt.Errorf("%w: fixture testcase identity multisets changed", ErrRefused) }
	}
	again, err := g.FixtureBinding(ctx, d)
	if err != nil { return domain.RedBase{}, err }
	if !reflect.DeepEqual(binding, again) { return domain.RedBase{}, fmt.Errorf("%w: fixture inputs changed during verification", ErrRefused) }
	tracked, err := trackedFiles(ctx, d.Checkout, binding.After)
	if err != nil { return domain.RedBase{}, err }
	_, _, tests := redTests(criteria, qa, tracked)
	tests = append(tests, domain.CriterionTest{Requirement: "fixture-migration", Fixture: &domain.FixtureCheckpoint{Binding: binding, Cases: baseline.counts}})
	return domain.RedBase{BaseSHA: binding.Before, TestsSHA: binding.After, QAFiles: slices.Clone(qa.SupplementaryFiles), CriteriaTests: tests}, nil
}

func fixtureCheckpoint(red domain.RedBase) (domain.FixtureCheckpoint, bool) {
	var checkpoint domain.FixtureCheckpoint
	present := false
	for _, test := range red.CriteriaTests {
		if test.Proof == "fixture" || test.Requirement == "fixture-migration" || test.Fixture != nil { present = true }
		if test.Fixture != nil { checkpoint = *test.Fixture }
	}
	return checkpoint, present
}

func (r *gateRun) fixtureHead(ctx context.Context, checkpoint domain.FixtureCheckpoint, results junitResults) error {
	if checkpoint.Receipt == "" || checkpoint.Generation != checkpoint.Binding.Generation || len(checkpoint.Audits) != 2 || checkpoint.Audits[0].Child == checkpoint.Audits[1].Child || len(r.d.Red.TestIDs) != 0 || r.d.Red.BaseSHA != checkpoint.Binding.Before || r.d.Red.TestsSHA != checkpoint.Binding.After || r.sha != checkpoint.Binding.After { return fmt.Errorf("%w: invalid or stale fixture-migration checkpoint", ErrRefused) }
	receipt := checkpoint.Receipt
	checkpoint.Receipt = ""
	body, err := json.Marshal(checkpoint)
	if err != nil { return fmt.Errorf("cannot bind fixture receipt: %w", err) }
	if receipt != fmt.Sprintf("%x", sha256.Sum256(body)) { return fmt.Errorf("%w: fixture receipt identity changed", ErrRefused) }
	if len(checkpoint.Reports) != 2 || r.d.Red.Repo == "" { return fmt.Errorf("%w: missing fixture suite evidence", ErrRefused) }
	for _, name := range []string{"fixture-baseline", "fixture-head"} {
		folder := filepath.Join(engine.RunFolder(r.d.RunBase), "red", r.d.Red.Repo)
		if checkpoint.Generation != "" {
			if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(checkpoint.Generation) { return fmt.Errorf("%w: invalid fixture generation identity", ErrRefused) }
			folder = filepath.Join(folder, "generations", checkpoint.Generation)
		}
		report, err := os.ReadFile(filepath.Join(folder, name, "junit.xml"))
		if err != nil { return fmt.Errorf("cannot read accepted fixture suite evidence: %w", err) }
		if fmt.Sprintf("%x", sha256.Sum256(report)) != checkpoint.Reports[name] { return fmt.Errorf("%w: accepted fixture suite evidence changed", ErrRefused) }
	}
	d := FixtureData{RedData: RedData{Checkout: r.d.Checkout, SHA: r.sha, RunBase: r.d.RunBase, DefaultBranch: r.d.DefaultBranch}, Before: checkpoint.Binding.Before, Generation:checkpoint.Generation}
	binding, err := r.gate.FixtureBinding(ctx, d)
	if err != nil { return err }
	if !reflect.DeepEqual(binding, checkpoint.Binding) { return fmt.Errorf("%w: fixture files, criteria or ownership changed after acceptance", ErrRefused) }
	if !reflect.DeepEqual(results.counts, checkpoint.Cases) || len(results.with(outcomeFailed, outcomeErrored, outcomeSkipped)) != 0 { return fmt.Errorf("%w: fixture testcase identities, outcomes or skips changed after acceptance", ErrRefused) }
	return nil
}
