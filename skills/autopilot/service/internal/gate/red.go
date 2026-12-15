package gate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

// RedData is what one red proof needs. SHA is the commit that adds QA's tests; its first parent is the red base.
// Previous is the repo's stored proof when this is a re-proof: it keeps that proof's red base, unless SHA merged
// newer commits of DefaultBranch.
type RedData struct {
	Checkout      string
	SHA           string
	Previous      domain.RedBase
	DefaultBranch string
	RunBase   string
	Overrides map[string]string
	Out       string
}

// RedResult is a new proof, without the repo name, and for a re-proof the QA test files it changed.
type RedResult struct {
	Proof          domain.RedBase
	ChangedQAFiles []string
	// Kept is a re-proof after a merge on which no red base builds: the tests only adapt to the merged API, and the
	// stored proof stands for them.
	Kept bool
}

// Red applies only QA's red-input files of SHA onto the red base. Red refs must fail by assertion; retained refs
// must pass independently on an untouched baseline. An error, skip, pass or missing red testcase is ErrNotRed. A re-proof must
// keep every QA test file, red test and criterion test of the previous proof. A re-proof after a merge of newer
// default branch commits proves the whole criteria set again, on the merged default branch commit plus the contract.
func (g *Gate) Red(ctx context.Context, d RedData) (RedResult, error) {
	proof, changed, kept, err := g.red(ctx, d)
	return RedResult{Proof: proof, ChangedQAFiles: changed, Kept: kept}, err
}

func (g *Gate) red(ctx context.Context, d RedData) (domain.RedBase, []string, bool, error) {
	for _, old := range d.Previous.CriteriaTests {
		if old.Fixture != nil || old.Proof == "fixture" || old.Requirement == "fixture-migration" {
			return domain.RedBase{}, nil, false, fmt.Errorf("%w: a fixture-migration checkpoint cannot switch proof modes", ErrRefused)
		}
	}
	sha, err := refuseUnlessAt(ctx, d.Checkout, d.SHA)
	if err != nil {
		return domain.RedBase{}, nil, false, err
	}
	criteria, qaFiles, err := loadRunTests(d.RunBase)
	if err != nil {
		return domain.RedBase{}, nil, false, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	for _, cr := range criteria.Criteria {
		for _, test := range cr.Tests {
			if test.Proof == "fixture" {
				return domain.RedBase{}, nil, false, fmt.Errorf("%w: fixture references require explicit fixture-accept, never assertion-red proof", ErrRefused)
			}
		}
	}
	if problems := engine.QAOwnershipProblems(criteria, qaFiles); len(problems) > 0 {
		return domain.RedBase{}, nil, false, fmt.Errorf("%w: run/criteria.json:\n  - %s", ErrRefused, strings.Join(problems, "\n  - "))
	}
	tracked, err := trackedFiles(ctx, d.Checkout, sha)
	if err != nil {
		return domain.RedBase{}, nil, false, fmt.Errorf("cannot list the files of %s: %w", sha, err)
	}
	files, tests := redTests(criteria, qaFiles, tracked)
	ids := junitNames(tests)
	if d.Previous.TestsSHA != "" && (extendedEvidence(criteria) || hasExtendedProof(d.Previous.CriteriaTests)) {
		if problems := droppedFromProof(d.Previous, files, tests); len(problems) > 0 {
			return domain.RedBase{}, nil, false, fmt.Errorf("%w: a re-proof keeps every stored proof identity and requirement:\n  - %s", ErrRefused, strings.Join(problems, "\n  - "))
		}
	}
	if len(ids) == 0 {
		if manualCriteriaOnly(criteria, qaFiles) {
			if d.Previous.TestsSHA != "" && !d.Previous.ManualOnly() {
				return domain.RedBase{}, nil, false, fmt.Errorf("%w: a manual-only checkpoint cannot replace a stored automated or pending proof", ErrRefused)
			}
			if problems := engine.ValidateCriteria(criteria, ""); len(problems) > 0 {
				return domain.RedBase{}, nil, false, fmt.Errorf("%w: run/criteria.json:\n  - %s", ErrRefused, strings.Join(problems, "\n  - "))
			}
			baseline := sha
			if d.Previous.TestsSHA != "" {
				if _, err := git(ctx, d.Checkout, "merge-base", "--is-ancestor", "--end-of-options", d.Previous.TestsSHA, sha); err != nil {
					return domain.RedBase{}, nil, false, fmt.Errorf("%w: manual-only checkpoint is not an ancestor of the current head: %w", ErrRefused, err)
				}
				baseline = d.Previous.BaseSHA
			}
			return domain.RedBase{BaseSHA: baseline, TestsSHA: sha, CriteriaTests: tests}, nil, false, nil
		}
		return domain.RedBase{}, nil, false, fmt.Errorf("%w: no criterion test of run/criteria.json is in a QA test file of %s at %s", ErrRefused, d.Checkout, sha)
	}
	base := d.Previous.BaseSHA
	afterMerge := false
	if d.Previous.TestsSHA != "" {
		merged, err := mergedDefault(ctx, d.Checkout, sha, d.DefaultBranch, d.Previous.BaseSHA)
		if err != nil {
			return domain.RedBase{}, nil, false, err
		}
		if merged != "" {
			afterMerge = true
			if base, err = mergedBase(ctx, d.Checkout, merged, d.Previous.BaseSHA); err != nil {
				return domain.RedBase{}, nil, false, err
			}
		} else if problems := droppedFromProof(d.Previous, files, tests); len(problems) > 0 {
			return domain.RedBase{}, nil, false, fmt.Errorf("%w: a re-proof keeps every test of the proof at %s:\n  - %s", ErrRefused, d.Previous.TestsSHA, strings.Join(problems, "\n  - "))
		}
	}
	parent, err := redBase(ctx, d.Checkout, sha, base)
	if err != nil {
		return domain.RedBase{}, nil, false, err
	}
	retainedParent := parent
	var changed []string
	if d.Previous.TestsSHA != "" {
		if changed, err = changedQAFiles(ctx, d.Checkout, d.Previous.TestsSHA, sha, union(d.Previous.QAFiles, files)); err != nil {
			return domain.RedBase{}, nil, false, err
		}
	}
	out, err := emptyFolder(d.Out)
	if err != nil {
		return domain.RedBase{}, nil, false, err
	}

	boxCtx, cancel := context.WithTimeout(ctx, g.d.Timeout)
	defer cancel()
	trees, err := newScratch(d.Checkout)
	if err != nil {
		return domain.RedBase{}, nil, false, err
	}
	// a fallback to the original red base swaps trees
	defer func() { trees.remove(ctx) }()
	det, results, err := g.redRun(boxCtx, trees, redRunData{parent: parent, sha: sha, files: files, overrides: d.Overrides, out: out})
	if err == nil && afterMerge && parent != d.Previous.BaseSHA && len(unbuilt(ids, results)) > 0 {
		// the merged red base does not build, as a field that both sides of a conflict added: the proof stays on
		// the original red base
		log.Warn().Ctx(ctx).Msgf("the red base %s of %s reports none of the red tests: the proof runs on the original red base %s", parent, sha, d.Previous.BaseSHA)
		if parent, err = redBase(ctx, d.Checkout, sha, d.Previous.BaseSHA); err != nil {
			return domain.RedBase{}, nil, false, err
		}
		if out, err = emptyFolder(d.Out); err != nil {
			return domain.RedBase{}, nil, false, err
		}
		trees.remove(ctx)
		if trees, err = newScratch(d.Checkout); err != nil {
			return domain.RedBase{}, nil, false, err
		}
		det, results, err = g.redRun(boxCtx, trees, redRunData{parent: parent, sha: sha, files: files, overrides: d.Overrides, out: out})
	}
	switch {
	case ctx.Err() != nil:
		return domain.RedBase{}, nil, false, fmt.Errorf("red proof of %s stopped: %w", sha, ctx.Err())
	case err != nil && boxCtx.Err() != nil:
		return domain.RedBase{}, nil, false, fmt.Errorf("red proof of %s hit its time box of %s: %w", sha, g.d.Timeout, err)
	case err != nil:
		return domain.RedBase{}, nil, false, err
	}
	if err := g.proveRetained(boxCtx, trees, retainedData{checkout: d.Checkout, sha: sha, parent: retainedParent, previousBase: d.Previous.BaseSHA, previous: d.Previous.CriteriaTests, tests: tests, overrides: d.Overrides, out: out}); err != nil {
		return domain.RedBase{}, nil, false, err
	}
	if problems := engine.ValidateCriteria(criteria, det.Language); len(problems) > 0 {
		return domain.RedBase{}, nil, false, fmt.Errorf("%w: run/criteria.json:\n  - %s", ErrRefused, strings.Join(problems, "\n  - "))
	}
	if missing := unbuilt(ids, results); afterMerge && len(missing) > 0 && len(notRed(ids, results)) == len(missing) &&
		adaptsOnly(d.Previous, ids, files, tests) {
		// some test packages build on no base: the merged one breaks and the original lacks the merged API that they
		// now use. Every test that builds is red again here; the others only adapt to that API, with no new red
		// test, and keep the stored proof. The gate proves them all green
		log.Warn().Ctx(ctx).Msgf("%d red tests of %s build on no red base; the tests only adapt to the merged API, so the proof at %s is kept for them: %s",
			len(missing), sha, d.Previous.TestsSHA, strings.Join(missing, ", "))
		return domain.RedBase{BaseSHA: d.Previous.BaseSHA, TestsSHA: sha, TestIDs: ids, QAFiles: files, CriteriaTests: tests}, changed, true, nil
	}
	if problems := notRed(ids, results); len(problems) > 0 {
		return domain.RedBase{}, nil, false, fmt.Errorf("%w for %s on base %s:\n  - %s", ErrNotRed, sha, parent, strings.Join(problems, "\n  - "))
	}
	return domain.RedBase{BaseSHA: parent, TestsSHA: sha, TestIDs: ids, QAFiles: files, CriteriaTests: tests}, changed, false, nil
}

// droppedFromProof lists the QA test files and criterion tests of the previous proof that a re-proof no longer has.
// The red ids are those tests' JUnit names, so keeping every criterion test also keeps every red id.
func droppedFromProof(previous domain.RedBase, files []string, tests []domain.CriterionTest) []string {
	var problems []string
	for _, old := range previous.QAFiles {
		if !slices.ContainsFunc(files, func(f string) bool { return engine.SameFile(f, old) }) {
			problems = append(problems, fmt.Sprintf("QA test file %s is dropped", old))
		}
	}
	for _, old := range previous.CriteriaTests {
		if old.Requirement != "" {
			if !keepsRequirement(old, tests) {
				problems = append(problems, fmt.Sprintf("required %s criterion %s is dropped or downgraded", old.Requirement, old.CriterionID))
			}
			continue
		}
		if !slices.ContainsFunc(tests, func(t domain.CriterionTest) bool { return sameCriterionTest(t, old) }) {
			if old.Proof == "retained" && slices.ContainsFunc(tests, func(t domain.CriterionTest) bool {
				copy := old
				copy.Proof = ""
				return sameCriterionTest(t, copy)
			}) {
				continue
			}
			problems = append(problems, fmt.Sprintf("criterion test %s (%s in %s) is dropped or changed", old.ID, old.JUnitName, old.File))
		}
	}
	return problems
}

func sameCriterionTest(a, b domain.CriterionTest) bool {
	return a.Requirement == b.Requirement && (a.Proof == "fixture") == (b.Proof == "fixture") && (a.Proof == "retained") == (b.Proof == "retained") &&
		(!b.HasInputs || a.HasInputs) &&
		(b.CriterionID == "" || a.CriterionID == b.CriterionID) &&
		a.ID == b.ID && a.JUnitName == b.JUnitName && engine.SameFile(a.File, b.File)
}

func junitNames(tests []domain.CriterionTest) []string {
	var ids []string
	for _, t := range tests {
		if t.Requirement != "" || t.Proof == "retained" || t.Proof == "fixture" {
			continue
		}
		if !slices.Contains(ids, t.JUnitName) {
			ids = append(ids, t.JUnitName)
		}
	}
	return ids
}

func union(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, f := range b {
		if !slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, f) }) {
			out = append(out, f)
		}
	}
	return out
}

// redBase is base when an earlier proof set it, which must be an ancestor of sha, else the first parent of sha.
func redBase(ctx context.Context, checkout, sha, base string) (string, error) {
	if base == "" {
		parent, err := git(ctx, checkout, "rev-parse", "--verify", "--quiet", "--end-of-options", fmt.Sprintf("%s^1", sha))
		if err != nil {
			return "", fmt.Errorf("%w: %s has no parent to be the red base: %w", ErrRefused, sha, err)
		}
		return parent, nil
	}
	parents, err := git(ctx, checkout, "rev-list", "--no-walk", "--parents", "--end-of-options", base)
	if err != nil {
		return "", fmt.Errorf("cannot read the red base %s: %w", base, err)
	}
	// a red base built after a merge is not on the branch, but its parents are
	tips := []string{base}
	if fields := strings.Fields(parents); builtRedBase(ctx, checkout, base) && len(fields) > 1 {
		tips = fields[1:]
	}
	for _, tip := range tips {
		if _, err := git(ctx, checkout, "merge-base", "--is-ancestor", "--end-of-options", tip, sha); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				return "", fmt.Errorf("%w: the red base %s is not an ancestor of %s", ErrRefused, tip, sha)
			}
			return "", fmt.Errorf("cannot compare the red base %s with %s: %w", tip, sha, err)
		}
	}
	return base, nil
}

const redBaseSubject = "autopilot red base:"

// builtRedBase tells whether commit is a red base that mergedBase wrote: its parents are the merged default branch
// commit and the branch commit with the contract
func builtRedBase(ctx context.Context, checkout, commit string) bool {
	subject, err := git(ctx, checkout, "log", "-1", "--format=%s", "--end-of-options", commit)
	return err == nil && strings.HasPrefix(subject, redBaseSubject)
}

// mergeTree merges the red base previous with merged. A conflict, such as both sides adding a line at one place,
// is merged again keeping the lines of both sides. It is empty when even that conflicts, as a binary file does.
func mergeTree(ctx context.Context, checkout, previous, merged string) (string, error) {
	tree, err := git(ctx, checkout, "merge-tree", "--write-tree", "--no-messages", previous, merged)
	if err == nil {
		return strings.Fields(tree)[0], nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return "", fmt.Errorf("cannot merge the red base %s with %s: %w", previous, merged, err)
	}
	attributes, err := os.CreateTemp("", "autopilot-union-*")
	if err != nil {
		return "", fmt.Errorf("cannot write the union merge attributes: %w", err)
	}
	defer func() {
		if err := os.Remove(attributes.Name()); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove %s", attributes.Name())
		}
	}()
	_, err = attributes.WriteString("* merge=union\n")
	if closeErr := attributes.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("cannot write the union merge attributes: %w", err)
	}
	tree, err = git(ctx, checkout, "-c", fmt.Sprintf("core.attributesFile=%s", attributes.Name()),
		"merge-tree", "--write-tree", "--no-messages", previous, merged)
	if err == nil {
		return strings.Fields(tree)[0], nil
	}
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return "", fmt.Errorf("cannot merge the red base %s with %s: %w", previous, merged, err)
}

// mergedBase is the red base of a re-proof after a merge: the merged default branch commit with the branch's
// work before QA's tests (the contract stubs) on top, since QA's tests import those stubs. It is merged itself
// when the previous red base is part of the default branch, and the previous red base when the two cannot merge.
func mergedBase(ctx context.Context, checkout, merged, previous string) (string, error) {
	if _, err := git(ctx, checkout, "merge-base", "--is-ancestor", "--end-of-options", previous, merged); err == nil {
		return merged, nil
	}
	tree, err := mergeTree(ctx, checkout, previous, merged)
	if err != nil {
		return "", err
	}
	if tree == "" {
		return previous, nil
	}
	contract := previous
	if builtRedBase(ctx, checkout, previous) {
		if contract, err = git(ctx, checkout, "rev-parse", "--verify", "--end-of-options", fmt.Sprintf("%s^2", previous)); err != nil {
			return "", fmt.Errorf("cannot read the contract commit of the red base %s: %w", previous, err)
		}
	}
	commit, err := git(ctx, checkout, "-c", "user.name=autopilot", "-c", "user.email=autopilot@localhost",
		"commit-tree", tree, "-p", merged, "-p", contract,
		"-m", fmt.Sprintf("%s %s with the contract of %s", redBaseSubject, merged, contract))
	if err != nil {
		return "", fmt.Errorf("cannot write the red base of %s and %s: %w", merged, previous, err)
	}
	if _, err := git(ctx, checkout, "update-ref", fmt.Sprintf("refs/autopilot/red-base/%s", commit), commit); err != nil {
		return "", fmt.Errorf("cannot keep the red base %s: %w", commit, err)
	}
	return commit, nil
}

// mergedDefault is the newest default branch commit that sha merged, when the red base base does not hold it yet;
// it is empty when sha merged nothing newer of the default branch than base already has.
func mergedDefault(ctx context.Context, checkout, sha, branch, base string) (string, error) {
	tip, err := fetchDefault(ctx, checkout, branch)
	if err != nil {
		return "", err
	}
	merged, err := git(ctx, checkout, "merge-base", "--end-of-options", sha, tip)
	if err != nil {
		return "", fmt.Errorf("cannot find the merge base of %s and origin/%s: %w", sha, branch, err)
	}
	if _, err := git(ctx, checkout, "merge-base", "--is-ancestor", "--end-of-options", merged, base); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return merged, nil
		}
		return "", fmt.Errorf("cannot compare %s with the red base %s: %w", merged, base, err)
	}
	return "", nil
}

type redRunData struct {
	parent    string
	sha       string
	files     []string
	overrides map[string]string
	out       string
}

func (g *Gate) redRun(ctx context.Context, trees *scratch, d redRunData) (Detected, junitResults, error) {
	dir, err := trees.add(ctx, "red", d.parent)
	if err != nil {
		return Detected{}, junitResults{}, err
	}
	args := append([]string{"checkout", "--quiet", d.sha, "--"}, d.files...)
	if _, err := git(ctx, dir, args...); err != nil {
		return Detected{}, junitResults{}, &profile.CouldNotRunError{Step: "apply QA's test files", Err: err}
	}
	dirs, err := testDirs(dir, filepath.Join(d.out, "red"), d.overrides, d.files)
	if err != nil {
		return Detected{}, junitResults{}, err
	}
	det, _, results, err := g.testRun(ctx, dirs, d.overrides)
	return det, results, err
}

// redTests picks QA's test files that the commit holds, with their real spelling, and the criterion tests in them.
func redTests(criteria engine.Criteria, qa engine.QATests, tracked []string) ([]string, []domain.CriterionTest) {
	var files []string
	for _, f := range qa.Files {
		if real, ok := trackedPath(tracked, f); ok {
			files = append(files, real)
		}
	}
	var tests []domain.CriterionTest
	owned := append(slices.Clone(qa.Files), qa.SupplementaryFiles...)
	for _, cr := range criteria.Criteria {
		if cr.Pending != "" {
			tests = append(tests, domain.CriterionTest{CriterionID: cr.ID, Requirement: "pending", HasInputs: cr.HasInputs})
		}
		if len(cr.ManualCases) > 0 {
			tests = append(tests, manualRequirement(cr))
		}
		for _, t := range cr.Tests {
			allowed := files
			if t.Proof == "retained" || t.Proof == "fixture" {
				allowed = owned
			}
			if _, ok := trackedPath(allowed, t.File); !ok {
				continue
			}
			if real, ok := trackedPath(tracked, t.File); ok {
				ref := domain.CriterionTest{ID: t.ID, JUnitName: t.JUnitName, File: real, Proof: t.Proof, CriterionID: cr.ID, HasInputs: cr.HasInputs}
				tests = append(tests, ref)
			}
		}
	}
	return files, tests
}

// adaptsOnly tells whether a re-proof keeps every test of the previous proof and adds no red test to it.
func adaptsOnly(previous domain.RedBase, ids, files []string, tests []domain.CriterionTest) bool {
	if len(droppedFromProof(previous, files, tests)) > 0 {
		return false
	}
	for _, id := range ids {
		if !slices.Contains(previous.TestIDs, id) {
			return false
		}
	}
	return true
}

// unbuilt lists the ids that the JUnit report does not hold, as the tests of a package that does not build.
func unbuilt(ids []string, results junitResults) []string {
	var missing []string
	for _, id := range ids {
		if _, ok := results.outcomeOf(id); !ok {
			missing = append(missing, id)
		}
	}
	return missing
}

func notRed(ids []string, results junitResults) []string {
	var problems []string
	for _, id := range ids {
		o, ok := results.outcomeOf(id)
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s is missing from the JUnit report", id))
		case o == outcomePassed:
			problems = append(problems, fmt.Sprintf("%s passes on the red base: it must fail by assertion", id))
		case o == outcomeErrored:
			problems = append(problems, fmt.Sprintf("%s errored (does not compile or import), which is not an assertion failure", id))
		case o == outcomeSkipped:
			problems = append(problems, fmt.Sprintf("%s is skipped on the red base", id))
		}
	}
	return problems
}

// redGreenCheck is check (b): the repo has a red proof whose tests commit the head descends from, QA's test files
// are unchanged since that commit, and every test it proved red passes on the head. A repo that holds no criterion
// test has nothing to prove, which is n/a.
func (r *gateRun) redGreenCheck(ctx context.Context, results junitResults) domain.CheckResult {
	check := domain.CheckResult{Name: CheckRedGreen, Status: domain.CheckFail}
	if fixture, present := fixtureCheckpoint(r.d.Red); present {
		if err := r.fixtureHead(ctx, fixture, results); err != nil {
			check.Detail = err.Error()
			return check
		}
		return domain.CheckResult{Name: CheckRedGreen, Status: domain.CheckPass, Detail: fmt.Sprintf("fixture-migration acceptance checkpoint at %s; untouched baseline %s; no assertion-red proof", r.sha, fixture.Binding.Before)}
	}
	checkout, sha, red := r.d.Checkout, r.sha, r.d.Red
	if red.TestsSHA == "" {
		criteria, qaFiles, err := loadRunTests(r.d.RunBase)
		if err != nil {
			check.Detail = err.Error()
			return check
		}
		here, err := trackedFiles(ctx, checkout, sha)
		if err != nil {
			return stepResult(ctx, CheckRedGreen, err)
		}
		if _, tests := redTests(criteria, qaFiles, here); !slices.ContainsFunc(tests, func(t domain.CriterionTest) bool { return t.Requirement == "" }) {
			return domain.CheckResult{Name: CheckRedGreen, Status: domain.CheckNotApplicable, Detail: "no criterion test of the run is in this repo"}
		}
		check.Detail = "no red proof for this repo: run `autopilot red` on the commit with QA's tests"
		return check
	}
	if _, err := git(ctx, checkout, "merge-base", "--is-ancestor", "--end-of-options", red.TestsSHA, sha); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			check.Detail = fmt.Sprintf("the red proof's tests commit %s is not an ancestor of the head", red.TestsSHA)
			return check
		}
		return stepResult(ctx, CheckRedGreen, err)
	}
	if red.ManualOnly() {
		criteria, qa, err := loadRunTests(r.d.RunBase)
		if err != nil {
			check.Detail = err.Error()
			return check
		}
		if !manualCriteriaOnly(criteria, qa) {
			check.Detail = "manual-only checkpoint requires explicit manual criteria and empty QA file lists; new automated evidence needs its own proof"
			return check
		}
		return domain.CheckResult{Name: CheckRedGreen, Status: domain.CheckNotApplicable, Detail: fmt.Sprintf("manual-only acceptance checkpoint at %s; no automated red proof", red.TestsSHA)}
	}
	qaFiles, err := engine.LoadQATests(r.d.RunBase)
	if err != nil {
		check.Detail = err.Error()
		return check
	}
	var dropped []string
	for _, f := range red.QAFiles {
		if !slices.ContainsFunc(qaFiles, func(q string) bool { return strings.EqualFold(q, f) }) {
			dropped = append(dropped, f)
		}
	}
	if len(dropped) > 0 {
		check.Detail = fmt.Sprintf("run/qa-tests.json no longer lists the red proof's QA test files: %s", strings.Join(dropped, ", "))
		return check
	}
	changed, err := changedQAFiles(ctx, checkout, red.TestsSHA, sha, red.QAFiles)
	if err != nil {
		return stepResult(ctx, CheckRedGreen, err)
	}
	if len(changed) > 0 {
		check.Detail = fmt.Sprintf("QA test files changed after the red proof at %s: %s; prove red again", red.TestsSHA, strings.Join(changed, ", "))
		return check
	}
	var problems []string
	for _, id := range red.TestIDs {
		o, ok := results.outcomeOf(id)
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s is missing on the head", id))
		case o != outcomePassed:
			problems = append(problems, fmt.Sprintf("%s %s on the head", id, o))
		}
	}
	if len(problems) > 0 {
		check.Detail = strings.Join(problems, "; ")
		return check
	}
	check.Status = domain.CheckPass
	check.Detail = fmt.Sprintf("%d tests proven red at %s pass on the head", len(red.TestIDs), red.TestsSHA)
	return check
}

// changedQAFiles lists the files among files that differ between from and to: edited, deleted or renamed away.
func changedQAFiles(ctx context.Context, checkout, from, to string, files []string) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	args := append([]string{"diff", "--name-only", "-z", "--no-renames", "--end-of-options", from, to, "--"}, files...)
	raw, err := gitRaw(ctx, checkout, args...)
	if err != nil {
		return nil, fmt.Errorf("cannot compare QA's test files: %w", err)
	}
	return splitZ(raw), nil
}
