package gate

import (
	"context"
	"errors"
	"fmt"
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
	wholeFiles, transplantFiles, tests := redTests(criteria, qaFiles, tracked)
	ids := junitNames(tests)
	if d.Previous.TestsSHA != "" && (extendedEvidence(criteria) || hasExtendedProof(d.Previous.CriteriaTests)) {
		if problems := droppedFromProof(d.Previous, wholeFiles, tests); len(problems) > 0 {
			return domain.RedBase{}, nil, false, fmt.Errorf("%w: a re-proof keeps every stored proof identity and requirement:\n  - %s", ErrRefused, strings.Join(problems, "\n  - "))
		}
	}
	retainedOnly := len(ids) == 0 && slices.ContainsFunc(tests, func(t domain.CriterionTest) bool { return t.Requirement == "" && t.Proof == "retained" })
	if len(ids) == 0 && !retainedOnly {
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
	if err := verifyOwnedTestsExtractable(ctx, d.Checkout, sha, tests); err != nil {
		return domain.RedBase{}, nil, false, fmt.Errorf("%w: %v", ErrRefused, err)
	}
	base := d.Previous.BaseSHA
	boxCtx, cancel := context.WithTimeout(ctx, g.d.Timeout)
	defer cancel()
	afterMerge := false
	merged := ""
	if d.Previous.TestsSHA != "" {
		merged, err = mergedDefault(ctx, d.Checkout, sha, d.DefaultBranch, d.Previous.BaseSHA)
		if err != nil {
			return domain.RedBase{}, nil, false, err
		}
		if merged != "" {
			afterMerge = true
			if base, err = g.mergedBase(boxCtx, mergedBaseData{checkout: d.Checkout, merged: merged, previous: d.Previous.BaseSHA, sha: sha, files: transplantFiles, overrides: d.Overrides, out: fmt.Sprintf("%s-composition", d.Out)}); err != nil {
				return domain.RedBase{}, nil, false, err
			}
		} else if problems := droppedFromProof(d.Previous, wholeFiles, tests); len(problems) > 0 {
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
		if changed, err = changedQAFiles(ctx, d.Checkout, d.Previous.TestsSHA, sha, union(d.Previous.QAFiles, transplantFiles)); err != nil {
			return domain.RedBase{}, nil, false, err
		}
	}
	out, err := emptyFolder(d.Out)
	if err != nil {
		return domain.RedBase{}, nil, false, err
	}

	trees, err := newScratch(d.Checkout)
	if err != nil {
		return domain.RedBase{}, nil, false, err
	}
	defer func() { trees.remove(ctx) }()
	var det Detected
	var results junitResults
	var unbuiltOnMerged []string
	if !retainedOnly {
		attempt := redRunData{parent: parent, sha: sha, files: transplantFiles, assertions: assertionSelection(tests), overrides: d.Overrides, out: out}
		det, results, err = g.redRun(boxCtx, trees, attempt)
		if err == nil && afterMerge && parent != d.Previous.BaseSHA {
			unbuiltOnMerged = unbuilt(ids, results)
		}
		if len(unbuiltOnMerged) > 0 {
			// QA's tests do not build on the merged red base, as stubs that lack a method the merged default branch
			// added to an interface: the proof stays on the original red base
			log.Warn().Ctx(ctx).Msgf("the red base %s of %s does not report the red tests %s: the proof runs on the original red base %s",
				parent, sha, strings.Join(unbuiltOnMerged, ", "), d.Previous.BaseSHA)
			// retained tests are existing tests: their baseline still renews on the merged default branch, which builds
			// without the contract stubs
			retainedParent = merged
			if parent, err = redBase(ctx, d.Checkout, sha, d.Previous.BaseSHA); err != nil {
				return domain.RedBase{}, nil, false, err
			}
			attempt.name, attempt.parent, attempt.out = "red-original", parent, filepath.Join(out, "original")
			det, results, err = g.redRun(boxCtx, trees, attempt)
		}
		switch {
		case ctx.Err() != nil:
			return domain.RedBase{}, nil, false, fmt.Errorf("red proof of %s stopped: %w", sha, ctx.Err())
		case err != nil && boxCtx.Err() != nil:
			return domain.RedBase{}, nil, false, fmt.Errorf("red proof of %s hit its time box of %s: %w", sha, g.d.Timeout, err)
		case err != nil:
			return domain.RedBase{}, nil, false, err
		}
	}
	retainedDet, err := g.proveRetained(boxCtx, trees, retainedData{checkout: d.Checkout, sha: sha, parent: retainedParent, previousBase: d.Previous.BaseSHA, previous: d.Previous.CriteriaTests, tests: tests, overrides: d.Overrides, out: out})
	if err != nil {
		return domain.RedBase{}, nil, false, err
	}
	if retainedOnly {
		det = retainedDet
	}
	if problems := engine.ValidateCriteria(criteria, det.Language); len(problems) > 0 {
		return domain.RedBase{}, nil, false, fmt.Errorf("%w: run/criteria.json:\n  - %s", ErrRefused, strings.Join(problems, "\n  - "))
	}
	if missing := unbuilt(ids, results); len(missing) > 0 && len(notRed(ids, results)) == len(missing) &&
		!slices.ContainsFunc(missing, func(id string) bool { return !slices.Contains(unbuiltOnMerged, id) }) &&
		adaptsOnly(d.Previous, ids, wholeFiles, tests) {
		// some test packages build on no red base: every test that builds is red again, the others only adapt to the
		// merged API, add no red test and keep the stored proof; the gate proves them all green
		log.Warn().Ctx(ctx).Msgf("%d red tests of %s build on no red base; they only adapt to the merged API, so the proof at %s is kept for them: %s",
			len(missing), sha, d.Previous.TestsSHA, strings.Join(missing, ", "))
		return domain.RedBase{BaseSHA: d.Previous.BaseSHA, TestsSHA: sha, TestIDs: ids, QAFiles: wholeFiles, CriteriaTests: tests}, changed, true, nil
	}
	upstream := d.Previous.UpstreamSHA
	if afterMerge && parent != d.Previous.BaseSHA {
		upstream = merged
	}
	var satisfied []string
	if len(notRed(ids, results)) > 0 {
		var refusals []string
		satisfied, refusals, err = g.satisfiedByUpstream(boxCtx, trees, upstreamData{
			red: redRunData{parent: upstream, sha: sha, files: transplantFiles, overrides: d.Overrides, out: out},
			branch: d.DefaultBranch, base: parent, previous: d.Previous, carried: upstream == d.Previous.UpstreamSHA,
			candidates: storedRedPassing(d.Previous, ids, tests, results),
		})
		if err != nil {
			return domain.RedBase{}, nil, false, err
		}
		if problems := notRed(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(satisfied, id) }), results); len(problems) > 0 {
			return domain.RedBase{}, nil, false, fmt.Errorf("%w for %s on base %s:\n  - %s", ErrNotRed, sha, parent, strings.Join(append(problems, refusals...), "\n  - "))
		}
	}
	if afterMerge && parent != d.Previous.BaseSHA && builtRedBase(ctx, d.Checkout, parent) {
		if _, err := git(boxCtx, d.Checkout, "update-ref", fmt.Sprintf("refs/autopilot/red-base/%s", parent), parent); err != nil {
			return domain.RedBase{}, nil, false, fmt.Errorf("cannot keep the verified red base %s: %w", parent, err)
		}
	}
	proof := domain.RedBase{BaseSHA: parent, TestsSHA: sha, TestIDs: ids, QAFiles: wholeFiles, CriteriaTests: tests}
	if len(satisfied) > 0 {
		proof.UpstreamSHA, proof.UpstreamTestIDs = upstream, satisfied
	}
	return proof, changed, false, nil
}

// storedRedPassing lists the ids that pass on the red base and that the previous proof proved red, with the same
// criterion test identity now as then.
func storedRedPassing(previous domain.RedBase, ids []string, tests []domain.CriterionTest, results junitResults) []string {
	var passing []string
	for _, id := range ids {
		if o, ok := results.outcomeOf(id); !ok || o != outcomePassed || !slices.Contains(previous.TestIDs, id) {
			continue
		}
		if slices.ContainsFunc(previous.CriteriaTests, func(old domain.CriterionTest) bool {
			return old.Requirement == "" && old.Proof == "" && old.JUnitName == id &&
				slices.ContainsFunc(tests, func(t domain.CriterionTest) bool { return t.Proof == "" && sameCriterionTest(t, old) })
		}) {
			passing = append(passing, id)
		}
	}
	return passing
}

type upstreamData struct {
	red        redRunData
	branch     string
	base       string
	previous   domain.RedBase
	carried    bool
	candidates []string
}

// satisfiedByUpstream picks the candidates that the default branch commit d.red.parent delivers on its own: the
// red base holds that commit, the default branch holds it, and the candidates pass on it and on the head. A carried
// upstream commit of the previous proof accepts only the tests that proof already found satisfied by it.
func (g *Gate) satisfiedByUpstream(ctx context.Context, trees *scratch, d upstreamData) ([]string, []string, error) {
	upstream := d.red.parent
	candidates := d.candidates
	if d.carried {
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(id string) bool { return !slices.Contains(d.previous.UpstreamTestIDs, id) })
	}
	if upstream == "" || len(candidates) == 0 {
		return nil, nil, nil
	}
	tip, err := fetchDefault(ctx, trees.checkout, d.branch)
	if err != nil {
		return nil, nil, err
	}
	for _, descendant := range []string{d.base, tip} {
		if _, err := git(ctx, trees.checkout, "merge-base", "--is-ancestor", "--end-of-options", upstream, descendant); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				return nil, []string{fmt.Sprintf("no stored red test is satisfied by upstream: %s is not an ancestor of %s", upstream, descendant)}, nil
			}
			return nil, nil, fmt.Errorf("cannot compare the default branch commit %s with %s: %w", upstream, descendant, err)
		}
	}
	onUpstream := d.red
	onUpstream.name, onUpstream.out = "red-upstream", filepath.Join(d.red.out, "upstream")
	onHead := d.red
	onHead.name, onHead.parent, onHead.out = "red-head", d.red.sha, filepath.Join(d.red.out, "head")
	var refusals []string
	satisfied := candidates
	for _, run := range []redRunData{onUpstream, onHead} {
		_, results, err := g.redRun(ctx, trees, run)
		if ctx.Err() != nil {
			return nil, nil, fmt.Errorf("red proof of %s stopped: %w", d.red.sha, ctx.Err())
		}
		if err != nil {
			return nil, []string{fmt.Sprintf("no stored red test is satisfied by upstream: the tests do not run on %s: %v", run.parent, err)}, nil
		}
		satisfied = slices.DeleteFunc(satisfied, func(id string) bool {
			o, ok := results.outcomeOf(id)
			if ok && o == outcomePassed {
				return false
			}
			refusals = append(refusals, fmt.Sprintf("%s does not pass on %s, so upstream %s does not satisfy it", id, run.parent, upstream))
			return true
		})
	}
	return satisfied, refusals, nil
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
		a.ID == b.ID && a.JUnitName == b.JUnitName && engine.SameFile(a.File, b.File) && a.OwnedTest == b.OwnedTest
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
	name       string
	parent     string
	sha        string
	files      []string
	assertions []profile.AssertionCase
	overrides  map[string]string
	out        string
}

func (g *Gate) redRun(ctx context.Context, trees *scratch, d redRunData) (Detected, junitResults, error) {
	name := d.name
	if name == "" {
		name = "red"
	}
	dir, err := trees.add(ctx, name, d.parent)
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
	if d.assertions != nil {
		if _, custom := d.overrides["test"]; custom {
			return Detected{}, junitResults{}, fmt.Errorf("%w: the test override cannot scope assertion-red execution", ErrRefused)
		}
		dirs.Assertions = make([]profile.AssertionCase, 0, len(d.assertions))
		for _, ref := range d.assertions {
			ref.File = filepath.Join(dir, ref.File)
			dirs.Assertions = append(dirs.Assertions, ref)
		}
	}
	det, _, results, err := g.testRun(ctx, dirs, d.overrides)
	return det, results, err
}

func assertionSelection(tests []domain.CriterionTest) []profile.AssertionCase {
	selection := make([]profile.AssertionCase, 0, len(tests))
	seen := map[profile.AssertionCase]bool{}
	for _, t := range tests {
		if t.Requirement != "" || t.Proof == "retained" || t.Proof == "fixture" {
			continue
		}
		ref := profile.AssertionCase{File: t.File, JUnitName: t.JUnitName}
		if !seen[ref] {
			seen[ref] = true
			selection = append(selection, ref)
		}
	}
	return selection
}

// redTests picks QA's test files that the commit holds, with their real spelling, and the criterion tests in them.
// wholeFiles holds whole-file red inputs (qa.Files); transplantFiles also includes files referenced by qa.Tests.
func redTests(criteria engine.Criteria, qa engine.QATests, tracked []string) ([]string, []string, []domain.CriterionTest) {
	var wholeFiles []string
	for _, f := range qa.Files {
		if real, ok := trackedPath(tracked, f); ok {
			wholeFiles = append(wholeFiles, real)
		}
	}
	transplantFiles := slices.Clone(wholeFiles)
	for _, qt := range qa.Tests {
		if real, ok := trackedPath(tracked, qt.File); ok {
			if !slices.ContainsFunc(transplantFiles, func(f string) bool { return strings.EqualFold(f, real) }) {
				transplantFiles = append(transplantFiles, real)
			}
		}
	}
	var tests []domain.CriterionTest
	ownedWhole := append(slices.Clone(qa.Files), qa.SupplementaryFiles...)
	ownedPerTest := append(slices.Clone(qa.Tests), qa.SupplementaryTests...)
	for _, cr := range criteria.Criteria {
		if cr.Pending != "" {
			tests = append(tests, domain.CriterionTest{CriterionID: cr.ID, Requirement: "pending", HasInputs: cr.HasInputs})
		}
		if len(cr.ManualCases) > 0 {
			tests = append(tests, manualRequirement(cr))
		}
		for _, t := range cr.Tests {
			real, ok := trackedPath(tracked, t.File)
			if !ok {
				continue
			}
			allowedWhole := wholeFiles
			if t.Proof == "retained" || t.Proof == "fixture" {
				allowedWhole = ownedWhole
			}
			// a merge import can add a retained test's file whole to supplementary_files: the per-test entry keeps
			// the stored per-test identity
			perTest := t.Proof == "retained" && slices.ContainsFunc(ownedPerTest, func(qt engine.QATest) bool {
				return engine.SameFile(qt.File, t.File) && engine.TestMatchesJUnit(qt.Name, t.JUnitName)
			})
			if _, ok := trackedPath(allowedWhole, t.File); ok && !perTest {
				ref := domain.CriterionTest{ID: t.ID, JUnitName: t.JUnitName, File: real, Proof: t.Proof, CriterionID: cr.ID, HasInputs: cr.HasInputs}
				tests = append(tests, ref)
				continue
			}
			if t.Proof == "fixture" {
				continue
			}
			candidates := qa.Tests
			if t.Proof == "retained" {
				candidates = ownedPerTest
			}
			for _, qt := range candidates {
				if engine.SameFile(qt.File, t.File) && engine.TestMatchesJUnit(qt.Name, t.JUnitName) {
					ref := domain.CriterionTest{ID: t.ID, JUnitName: t.JUnitName, File: real, OwnedTest: qt.Name, Proof: t.Proof, CriterionID: cr.ID, HasInputs: cr.HasInputs}
					tests = append(tests, ref)
					break
				}
			}
		}
	}
	return wholeFiles, transplantFiles, tests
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
		criteria, qaFiles, err := r.runTests()
		if err != nil {
			check.Detail = err.Error()
			return check
		}
		here, err := trackedFiles(ctx, checkout, sha)
		if err != nil {
			return stepResult(ctx, CheckRedGreen, err)
		}
		if _, _, tests := redTests(criteria, qaFiles, here); !slices.ContainsFunc(tests, func(t domain.CriterionTest) bool { return t.Requirement == "" }) {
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
		criteria, qa, err := r.runTests()
		if err != nil {
			check.Detail = err.Error()
			return check
		}
		qa, err = withoutMergeImports(ctx, r.d.RunBase, checkout, sha, qa)
		if err != nil {
			return stepResult(ctx, CheckRedGreen, err)
		}
		if !manualCriteriaOnly(criteria, qa) {
			check.Detail = "manual-only checkpoint requires explicit manual criteria and empty QA file lists; new automated evidence needs its own proof"
			return check
		}
		return domain.CheckResult{Name: CheckRedGreen, Status: domain.CheckNotApplicable, Detail: fmt.Sprintf("manual-only acceptance checkpoint at %s; no automated red proof", red.TestsSHA)}
	}
	var qaManifest engine.QATests
	var err error
	if r.d.Migration != nil {
		_, qaManifest, err = r.runTests()
	} else {
		qaManifest, err = engine.LoadQATestManifest(r.d.RunBase)
	}
	if err != nil {
		check.Detail = err.Error()
		return check
	}
	var dropped []string
	for _, f := range red.QAFiles {
		if !slices.ContainsFunc(qaManifest.Files, func(q string) bool { return strings.EqualFold(q, f) }) {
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
	var perTestProblems []string
	checkedPerTest := map[string]bool{}
	for _, ct := range red.CriteriaTests {
		if ct.Requirement != "" || ct.Proof == "retained" || ct.Proof == "fixture" || ct.OwnedTest == "" {
			continue
		}
		key := fmt.Sprintf("%s\x00%s", strings.ToLower(ct.File), ct.OwnedTest)
		if checkedPerTest[key] {
			continue
		}
		checkedPerTest[key] = true
		stillOwned := slices.ContainsFunc(qaManifest.Files, func(q string) bool { return engine.SameFile(q, ct.File) }) ||
			slices.ContainsFunc(qaManifest.Tests, func(qt engine.QATest) bool { return engine.SameFile(qt.File, ct.File) && qt.Name == ct.OwnedTest })
		if !stillOwned {
			perTestProblems = append(perTestProblems, fmt.Sprintf("run/qa-tests.json no longer lists the red proof's QA test %s in %s", ct.OwnedTest, ct.File))
			continue
		}
		if err := verifyOwnedTestUnchanged(ctx, checkout, red.TestsSHA, sha, ct.File, ct.OwnedTest); err != nil {
			perTestProblems = append(perTestProblems, fmt.Sprintf("QA test %s in %s changed after the red proof at %s: %v; prove red again", ct.OwnedTest, ct.File, red.TestsSHA, err))
		}
	}
	if len(perTestProblems) > 0 {
		check.Detail = strings.Join(perTestProblems, "; ")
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
	if len(red.UpstreamTestIDs) > 0 {
		check.Detail = fmt.Sprintf("%s; %d of them stored red tests satisfied by upstream %s", check.Detail, len(red.UpstreamTestIDs), red.UpstreamSHA)
	}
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

func verifyOwnedTestsExtractable(ctx context.Context, checkout, sha string, tests []domain.CriterionTest) error {
	bodies := map[string]string{}
	checked := map[string]bool{}
	var problems []string
	for _, ct := range tests {
		if ct.OwnedTest == "" || ct.Requirement != "" {
			continue
		}
		key := fmt.Sprintf("%s\x00%s", strings.ToLower(ct.File), ct.OwnedTest)
		if checked[key] {
			continue
		}
		checked[key] = true
		body, ok := bodies[ct.File]
		if !ok {
			var err error
			body, err = gitRaw(ctx, checkout, "show", fmt.Sprintf("%s:%s", sha, ct.File))
			if err != nil {
				problems = append(problems, fmt.Sprintf("cannot read %s at %s: %v", ct.File, sha, err))
				continue
			}
			bodies[ct.File] = body
		}
		if _, err := engine.ExtractTest(ct.File, body, ct.OwnedTest); err != nil {
			problems = append(problems, fmt.Sprintf("owned QA test %q in %s: %v", ct.OwnedTest, ct.File, err))
			continue
		}
		if _, err := engine.FileEnvelope(ct.File, body); err != nil {
			problems = append(problems, fmt.Sprintf("shared QA test file %s: %v", ct.File, err))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("per-test QA ownership at %s:\n  - %s", sha, strings.Join(problems, "\n  - "))
	}
	return nil
}

func verifyOwnedTestUnchanged(ctx context.Context, checkout, from, to, file, ownedTest string) error {
	beforeFile, err := gitRaw(ctx, checkout, "show", fmt.Sprintf("%s:%s", from, file))
	if err != nil {
		return fmt.Errorf("cannot read %s at %s: %w", file, from, err)
	}
	afterFile, err := gitRaw(ctx, checkout, "show", fmt.Sprintf("%s:%s", to, file))
	if err != nil {
		return fmt.Errorf("cannot read %s at %s: %w", file, to, err)
	}
	return engine.VerifyOwnedTestUnchanged(file, beforeFile, afterFile, ownedTest)
}
