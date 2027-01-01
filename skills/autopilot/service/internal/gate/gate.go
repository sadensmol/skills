// Package gate runs the service's own test checks on an exact commit: the red proof of QA's tests and the hard gate.
// Every check runs in a detached temporary worktree, so the run's own checkout is never touched.
package gate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

// the six checks of a verdict, in the order the verdict lists them.
const (
	CheckTestsPass    = "tests-pass"
	CheckRedGreen     = "red-green"
	CheckCriteria     = "criteria"
	CheckDiffCoverage = "diff-coverage"
	CheckMutation     = "mutation"
	CheckTestCount    = "test-count"
)

var checkOrder = []string{CheckTestsPass, CheckRedGreen, CheckCriteria, CheckDiffCoverage, CheckMutation, CheckTestCount}

var (
	// ErrRefused means the gate did not start: the commit, the tree or the run's files are not what it needs.
	ErrRefused = errors.New("gate refused")
	// ErrNotRed means QA's tests did not all fail by assertion on the red base.
	ErrNotRed = errors.New("red not proven")
)

var shaPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

const cleanupTimeout = time.Minute

// ManualQADiffCoverageMin is the diff coverage floor of a manual-QA repo that sets no diff_coverage_min override.
const ManualQADiffCoverageMin = 50

// IProfile runs a repo's tests and measurements; profile.Profile is the real one.
type IProfile interface {
	Probe(ctx context.Context, d profile.Dirs) error
	Validate(ctx context.Context, d profile.Dirs) error
	Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error)
	CountTests(ctx context.Context, d profile.Dirs) (profile.TestRun, error)
	DiffCoverage(ctx context.Context, d profile.Dirs, coverage, compareRef string) (profile.DiffCoverage, error)
	Mutation(ctx context.Context, d profile.Dirs, files []string) (profile.Mutation, error)
	TestID(repoDir string, c profile.JUnitCase) string
	AssertionFailure(f profile.Failure) bool
	Parent(c profile.JUnitCase) (profile.JUnitCase, bool)
	UnreportedCode(d profile.Dirs, coverage string, files []string) ([]string, error)
}

// Detected is the profile of a checkout with the data the gate reads from it.
type Detected struct {
	Profile         IProfile
	Language        profile.Language
	Floors          profile.Floors
	SkipMarkers     []*regexp.Regexp
	CriticalModules []string
}

// DetectFunc picks the profile of a checkout and applies the repo's overrides.
type DetectFunc func(dir string, overrides map[string]string) (Detected, error)

// DetectProfile is the DetectFunc of the real language profiles.
func DetectProfile(dir string, overrides map[string]string) (Detected, error) {
	p, err := profile.Detect(dir, overrides)
	if err != nil {
		return Detected{}, err
	}
	return Detected{Profile: p, Language: p.Language, Floors: p.Floors, SkipMarkers: p.SkipMarkers, CriticalModules: p.CriticalModules}, nil
}

type Data struct {
	Detect DetectFunc
	// Timeout is the time box of one red proof or one gate run.
	Timeout time.Duration
}

type Gate struct {
	d Data
}

func New(d Data) *Gate {
	return &Gate{d: d}
}

// RunData is what one gate run needs.
type RunData struct {
	Migration *domain.ProofMigrationProposal
	// Checkout is the run's worktree of the repo; its HEAD must be SHA and its tree clean.
	Checkout string
	SHA      string
	// RunBase is the run's folder that holds run/criteria.json and run/qa-tests.json.
	RunBase       string
	DefaultBranch string
	Overrides     map[string]string
	// ManualQA marks a repo that the owner tries by hand before the merge: the mutation check is skipped, and the
	// diff coverage floor is ManualQADiffCoverageMin unless Overrides sets diff_coverage_min.
	ManualQA bool
	// Red is the repo's red proof; an empty TestsSHA means none.
	Red domain.RedBase
	// OtherCheckouts are the run's worktrees of the product's other repos, where a criterion test may live.
	OtherCheckouts []string
	// Out takes the reports and logs; it is emptied first.
	Out string
}

// Result is the gate's verdict for the full SHA.
type Result struct {
	SHA    string
	Checks []domain.CheckResult
	Manual []string
}

// Run runs the six checks on SHA. A refused start is ErrRefused; a cancelled ctx is an error with no result. A check
// that cannot run is recorded as could-not-run; a time box hit fails every check that had not finished. Test-count
// and then mutation run after the gate time box, each in its own time box; a test-count time box hit is
// could-not-run.
func (g *Gate) Run(ctx context.Context, d RunData) (Result, error) {
	if d.Migration != nil {
		if err := g.RequireMigrationHead(ctx, d); err != nil { return Result{}, err }
	}
	sha, err := refuseUnlessAt(ctx, d.Checkout, d.SHA)
	if err != nil {
		return Result{}, err
	}
	out, err := emptyFolder(d.Out)
	if err != nil {
		return Result{}, err
	}
	boxCtx, cancel := context.WithTimeout(ctx, g.d.Timeout)
	defer cancel()
	trees, err := newScratch(d.Checkout)
	if err != nil {
		return Result{}, err
	}
	defer trees.remove(ctx)

	r := &gateRun{gate: g, d: d, sha: sha, out: out, trees: trees, checks: newChecks()}
	r.run(boxCtx)
	boxHit := boxCtx.Err() != nil
	if ctx.Err() != nil {
		return Result{}, fmt.Errorf("gate of %s stopped: %w", sha, ctx.Err())
	}
	// test-count runs the whole suite a third time, at the merge base, so it gets a time box of its own
	if !boxHit && r.testCount != nil {
		countCtx, cancelCount := context.WithTimeout(ctx, g.d.Timeout)
		count := r.testCount(countCtx)
		timedOut := countCtx.Err() != nil
		cancelCount()
		if ctx.Err() != nil {
			return Result{}, fmt.Errorf("gate of %s stopped: %w", sha, ctx.Err())
		}
		if timedOut {
			count = domain.CheckResult{Name: CheckTestCount, Status: domain.CheckCouldNotRun,
				Detail: fmt.Sprintf("time box of %s hit while the tests ran at the merge base", g.d.Timeout)}
		}
		r.checks.set(count)
	}
	// mutation runs last, in its own time box (the profile's mutation timeout), after the gate time box
	if !boxHit && r.mutation != nil {
		r.checks.set(r.mutation(ctx))
		if ctx.Err() != nil {
			return Result{}, fmt.Errorf("gate of %s stopped: %w", sha, ctx.Err())
		}
	}
	if boxHit {
		r.checks.fillRest(domain.CheckFail, fmt.Sprintf("gate time box of %s hit", g.d.Timeout))
	}
	return Result{SHA: sha, Checks: r.checks.list(), Manual: r.manual}, nil
}

type gateRun struct {
	gate   *Gate
	d      RunData
	sha    string
	out    string
	trees  *scratch
	checks *checks
	manual []string
	// testCount and mutation are the checks that run after the gate time box, each in a time box of its own.
	testCount func(ctx context.Context) domain.CheckResult
	mutation  func(ctx context.Context) domain.CheckResult
	// testRel is the test folder of the run, relative to the repo; the base run tests the same folder.
	testRel string
}

// qaFiles are QA's test files of the run that this repo holds at the head, with their real spelling. Without the
// run's test lists it has none: the tests run in the default folder, and the criteria checks report the lists.
func (r *gateRun) qaFiles(ctx context.Context) ([]string, error) {
	criteria, qaFiles, err := r.runTests()
	if err != nil {
		return nil, nil
	}
	tracked, err := trackedFiles(ctx, r.d.Checkout, r.sha)
	if err != nil {
		return nil, fmt.Errorf("cannot list the files of %s: %w", r.sha, err)
	}
	_, files, tests := redTests(criteria, qaFiles, tracked)
	for _, t := range tests {
		if (t.Proof == "retained" || t.Proof == "fixture") && t.Requirement == "" {
			files = append(files, t.File)
		}
	}
	return files, nil
}

// run fills the checks; it stops early when the time box ends or nothing more can run.
func (r *gateRun) run(ctx context.Context) {
	// set first, so a time box hit or an abort cannot turn the skipped check into a fail
	if r.d.ManualQA {
		r.checks.set(domain.CheckResult{Name: CheckMutation, Status: domain.CheckNotApplicable, Detail: "skipped: the owner tests this repo by hand"})
	} else if strings.TrimSpace(r.d.Overrides["critical_modules"]) == "" {
		r.checks.set(domain.CheckResult{Name: CheckMutation, Status: domain.CheckNotApplicable, Detail: "skipped: no critical_modules configured"})
	}
	compare, err := fetchDefault(ctx, r.d.Checkout, r.d.DefaultBranch)
	if err != nil {
		r.abort(ctx, err)
		return
	}
	head, err := r.trees.add(ctx, "head", r.sha)
	if err != nil {
		r.abort(ctx, err)
		return
	}
	qaFiles, err := r.qaFiles(ctx)
	if err != nil {
		r.abort(ctx, err)
		return
	}
	headDirs, err := testDirs(head, filepath.Join(r.out, "head"), r.d.Overrides, qaFiles)
	if err != nil {
		r.abort(ctx, err)
		return
	}
	if r.testRel, err = filepath.Rel(head, headDirs.Repo); err != nil {
		r.abort(ctx, err)
		return
	}
	changed, err := changedFiles(ctx, head, compare, r.sha)
	if err != nil {
		r.abort(ctx, err)
		return
	}
	if unrun := profile.UnrunTestFiles(head, r.d.Overrides, headDirs.Repo, changed); len(unrun) > 0 {
		detail := fmt.Sprintf("changed test files sit outside the test folder %s, so this gate cannot run them: %s; move them into that folder, or split the work into one issue per test folder",
			filepath.ToSlash(r.testRel), strings.Join(unrun, ", "))
		r.checks.set(domain.CheckResult{Name: CheckTestsPass, Status: domain.CheckFail, Detail: detail})
		r.checks.fillRest(domain.CheckFail, "not run: tests-pass failed")
		return
	}
	det, run, results, err := r.gate.testRun(ctx, headDirs, r.d.Overrides)
	if err != nil {
		r.abort(ctx, err)
		return
	}
	if r.d.Migration != nil {
		if err := det.Profile.Validate(ctx, headDirs); err != nil {
			r.abort(ctx, fmt.Errorf("unfiltered migration gate typecheck failed: %w", err))
			return
		}
	}
	if _, set := r.d.Overrides["diff_coverage_min"]; r.d.ManualQA && !set {
		det.Floors.DiffCoverageMin = ManualQADiffCoverageMin
	}
	tests := testsPassCheck(run.ExitCode, results)
	if tests.Status == domain.CheckPass {
		tests = r.againCheck(ctx, det, headDirs.Repo, tests)
	}
	r.checks.set(tests)
	r.checks.set(r.redGreenCheck(ctx, results))
	criteria, manual := r.criteriaCheck(ctx, det.Language, results)
	r.checks.set(criteria)
	r.manual = manual
	if ctx.Err() != nil {
		return
	}
	r.checks.set(diffCoverageCheck(ctx, det, headDirs, run.Coverage, compare, r.sha))
	if ctx.Err() != nil {
		return
	}
	r.testCount = func(ctx context.Context) domain.CheckResult {
		return r.testCountCheck(ctx, det, compare, results)
	}
	if r.d.ManualQA {
		return
	}
	if len(det.CriticalModules) == 0 {
		r.checks.set(domain.CheckResult{Name: CheckMutation, Status: domain.CheckNotApplicable, Detail: "skipped: no critical_modules configured"})
		return
	}
	r.mutation = func(ctx context.Context) domain.CheckResult {
		dirs := headDirs
		dirs.Base = compare
		dirs.Baseline = run.Duration
		return mutationCheck(ctx, det, dirs, compare, r.sha, r.testRel)
	}
}

func (r *gateRun) againCheck(ctx context.Context, det Detected, head string, passed domain.CheckResult) domain.CheckResult {
	dirs := profile.Dirs{Repo: head, Out: filepath.Join(r.out, "head-again")}
	if err := os.MkdirAll(dirs.Out, 0o755); err != nil {
		return stepResult(ctx, CheckTestsPass, fmt.Errorf("cannot create report folder: %w", err))
	}
	repeat := det.Profile.Tests
	targeted := false
	if stability, ok := det.Profile.(interface {
		StabilityTests(context.Context, profile.Dirs, []string) (profile.TestRun, error)
	}); ok && (det.Language == profile.LanguagePython || det.Language == profile.LanguageGo || det.Language == profile.LanguageNode) {
		_, fixture := fixtureCheckpoint(r.d.Red)
		_, custom := r.d.Overrides["test"]
		if !fixture && !custom {
			files, err := r.qaFiles(ctx)
			if err != nil {
				return stepResult(ctx, CheckTestsPass, err)
			}
			for i, file := range files {
				rel, err := filepath.Rel(r.testRel, file)
				if err != nil {
					return stepResult(ctx, CheckTestsPass, err)
				}
				files[i] = rel
			}
			targeted = len(files) > 0
			repeat = func(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
				return stability.StabilityTests(ctx, d, files)
			}
		}
	}
	again, err := repeat(ctx, dirs)
	if err != nil {
		return stepResult(ctx, CheckTestsPass, err)
	}
	cases, err := readJUnit(again.JUnit)
	if err != nil {
		return stepResult(ctx, CheckTestsPass, &profile.CouldNotRunError{Step: "JUnit report of the second test run", Err: err})
	}
	results := newJUnitResults(cases, det.Profile, head)
	if checkpoint, present := fixtureCheckpoint(r.d.Red); present {
		if err := r.fixtureHead(ctx, checkpoint, results); err != nil {
			return domain.CheckResult{Name: CheckTestsPass, Status: domain.CheckFail, Detail: err.Error()}
		}
	}
	check := flakyCheck(passed, again.ExitCode, results)
	if check.Status != domain.CheckPass {
		return check
	}
	if targeted {
		if red := r.redGreenCheck(ctx, results); red.Status == domain.CheckFail {
			return domain.CheckResult{Name: CheckTestsPass, Status: domain.CheckFail, Detail: fmt.Sprintf("stability repeat: %s", red.Detail)}
		}
		if criteria, _ := r.criteriaCheck(ctx, det.Language, results); criteria.Status != domain.CheckPass {
			return domain.CheckResult{Name: CheckTestsPass, Status: criteria.Status, Detail: fmt.Sprintf("stability repeat: %s", criteria.Detail)}
		}
		check.Detail = fmt.Sprintf("%s; fresh criterion-file stability repeat: %d tests ran, none failed", passed.Detail, results.ran)
	}
	return check
}

// abort records err for every check left, unless the time box ended the step: Run fills those as fails.
func (r *gateRun) abort(ctx context.Context, err error) {
	if ctx.Err() == nil {
		r.checks.fillRest(domain.CheckCouldNotRun, err.Error())
	}
}

// testDirs are the folders of one test run in the worktree tree: the tests run in the test folder of the QA test
// files (profile.TestDirFor).
func testDirs(tree, out string, overrides map[string]string, qaFiles []string) (profile.Dirs, error) {
	dir, err := profile.TestDirFor(tree, overrides, qaFiles)
	if err != nil {
		return profile.Dirs{}, fmt.Errorf("cannot find the test folder: %w", err)
	}
	return profile.Dirs{Repo: dir, Out: out}, nil
}

// testRun detects the profile in dirs.Repo, probes its tools and runs the tests.
func (g *Gate) testRun(ctx context.Context, dirs profile.Dirs, overrides map[string]string) (Detected, profile.TestRun, junitResults, error) {
	return g.runTests(ctx, dirs, overrides, false)
}

// countRun is testRun for a run that only counts the tests: it skips coverage, which the base may not support.
func (g *Gate) countRun(ctx context.Context, dirs profile.Dirs, overrides map[string]string) (Detected, profile.TestRun, junitResults, error) {
	return g.runTests(ctx, dirs, overrides, true)
}

func (g *Gate) runTests(ctx context.Context, dirs profile.Dirs, overrides map[string]string, count bool) (Detected, profile.TestRun, junitResults, error) {
	if err := os.MkdirAll(dirs.Out, 0o755); err != nil {
		return Detected{}, profile.TestRun{}, junitResults{}, fmt.Errorf("cannot create report folder: %w", err)
	}
	det, err := g.d.Detect(dirs.Repo, overrides)
	if err != nil {
		return Detected{}, profile.TestRun{}, junitResults{}, fmt.Errorf("cannot detect the test profile: %w", err)
	}
	if err := det.Profile.Probe(ctx, dirs); err != nil {
		return Detected{}, profile.TestRun{}, junitResults{}, err
	}
	tests := det.Profile.Tests
	if count {
		tests = det.Profile.CountTests
	}
	run, err := tests(ctx, dirs)
	if err != nil {
		return Detected{}, profile.TestRun{}, junitResults{}, err
	}
	var cases []junitCase
	for _, path := range append([]string{run.JUnit}, run.AdditionalJUnit...) {
		batch, err := readJUnit(path)
		if err != nil {
			return Detected{}, profile.TestRun{}, junitResults{}, &profile.CouldNotRunError{Step: "JUnit report", Err: err}
		}
		cases = append(cases, batch...)
	}
	return det, run, newJUnitResults(cases, det.Profile, dirs.Repo), nil
}

// checks holds the result of each named check; a check not yet set is filled at the end.
type checks struct {
	results map[string]domain.CheckResult
}

func newChecks() *checks {
	return &checks{results: map[string]domain.CheckResult{}}
}

func (c *checks) set(result domain.CheckResult) {
	c.results[result.Name] = result
}

func (c *checks) fillRest(status domain.CheckStatus, detail string) {
	for _, name := range checkOrder {
		if _, ok := c.results[name]; !ok {
			c.results[name] = domain.CheckResult{Name: name, Status: status, Detail: detail}
		}
	}
}

func (c *checks) list() []domain.CheckResult {
	list := make([]domain.CheckResult, 0, len(checkOrder))
	for _, name := range checkOrder {
		list = append(list, c.results[name])
	}
	return list
}

// stepResult records a step that returned an error: could-not-run, or a fail when the time box ended it.
func stepResult(ctx context.Context, name string, err error) domain.CheckResult {
	if ctx.Err() != nil {
		return domain.CheckResult{Name: name, Status: domain.CheckFail, Detail: fmt.Sprintf("time box hit: %s", err)}
	}
	return domain.CheckResult{Name: name, Status: domain.CheckCouldNotRun, Detail: err.Error()}
}

// refuseUnlessAt returns the full SHA when the checkout's HEAD is sha and its tree is clean.
func refuseUnlessAt(ctx context.Context, checkout, sha string) (string, error) {
	if !shaPattern.MatchString(sha) {
		return "", fmt.Errorf("%w: --sha %q is not a commit SHA in lowercase hex", ErrRefused, sha)
	}
	full, err := git(ctx, checkout, "rev-parse", "--verify", "--quiet", "--end-of-options", fmt.Sprintf("%s^{commit}", sha))
	if err != nil {
		return "", fmt.Errorf("%w: %s is not a commit of %s: %w", ErrRefused, sha, checkout, err)
	}
	head, err := git(ctx, checkout, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("%w: cannot read HEAD of %s: %w", ErrRefused, checkout, err)
	}
	if head != full {
		return "", fmt.Errorf("%w: HEAD of %s is %s, not --sha %s", ErrRefused, checkout, head, full)
	}
	status, err := git(ctx, checkout, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", fmt.Errorf("%w: cannot read the status of %s: %w", ErrRefused, checkout, err)
	}
	if status != "" {
		return "", fmt.Errorf("%w: the tree of %s is dirty; commit or remove: %s", ErrRefused, checkout, strings.ReplaceAll(status, "\n", ", "))
	}
	return full, nil
}

// fetchDefault updates origin's default branch and returns its SHA. An explicit refspec keeps the branch name
// from ever being read as an option.
func fetchDefault(ctx context.Context, checkout, branch string) (string, error) {
	remote := fmt.Sprintf("refs/remotes/origin/%s", branch)
	if _, err := git(ctx, checkout, "fetch", "--quiet", "origin", fmt.Sprintf("+refs/heads/%s:%s", branch, remote)); err != nil {
		return "", &profile.CouldNotRunError{Step: fmt.Sprintf("fetch origin/%s", branch), Err: err}
	}
	sha, err := git(ctx, checkout, "rev-parse", "--verify", "--quiet", "--end-of-options", fmt.Sprintf("%s^{commit}", remote))
	if err != nil {
		return "", &profile.CouldNotRunError{Step: fmt.Sprintf("resolve origin/%s", branch), Err: err}
	}
	return sha, nil
}

// trackedFiles lists the files of rev, as repo-relative slash paths.
func trackedFiles(ctx context.Context, dir, rev string) ([]string, error) {
	raw, err := gitRaw(ctx, dir, "ls-tree", "-r", "-z", "--name-only", "--end-of-options", rev)
	if err != nil {
		return nil, err
	}
	return splitZ(raw), nil
}

// trackedPath finds file among tracked, ignoring case as macOS file systems do; ok is false when it is not there.
func trackedPath(tracked []string, file string) (string, bool) {
	clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(file)), "./")
	for _, t := range tracked {
		if strings.EqualFold(t, clean) {
			return t, true
		}
	}
	return "", false
}

func splitZ(raw string) []string {
	var list []string
	for _, s := range strings.Split(raw, "\x00") {
		if s != "" {
			list = append(list, s)
		}
	}
	return list
}

// emptyFolder makes dir empty and returns it with symlinks resolved.
func emptyFolder(dir string) (string, error) {
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("cannot empty %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("cannot create %s: %w", dir, err)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	return real, nil
}

// scratch holds the detached temporary worktrees of one check.
type scratch struct {
	checkout string
	dir      string
	trees    []string
}

func newScratch(checkout string) (*scratch, error) {
	dir, err := os.MkdirTemp("", "autopilot-gate-")
	if err != nil {
		return nil, fmt.Errorf("cannot create a temporary folder: %w", err)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s: %w", dir, err)
	}
	return &scratch{checkout: checkout, dir: real}, nil
}

// add makes a detached worktree of rev.
func (s *scratch) add(ctx context.Context, name, rev string) (string, error) {
	path := filepath.Join(s.dir, name)
	s.trees = append(s.trees, path)
	if _, err := git(ctx, s.checkout, "worktree", "add", "--quiet", "--detach", "--", path, rev); err != nil {
		return "", &profile.CouldNotRunError{Step: fmt.Sprintf("worktree of %s", rev), Err: err}
	}
	return path, nil
}

// remove deletes every worktree and the temporary folder, also after a time box hit or a cancel. A failure is
// logged, not returned: the verdict is already decided and a left-over folder does not change it.
func (s *scratch) remove(ctx context.Context) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	// a cancelled worktree add leaves the tree locked as initializing, sometimes before its .git file exists: git
	// removes such a tree only with a double force, and only once its folder is gone
	for _, tree := range s.trees {
		if err := os.RemoveAll(tree); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove the gate folder %s", tree)
		}
		if _, err := git(cleanCtx, s.checkout, "worktree", "remove", "--force", "--force", "--", tree); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove the gate worktree %s", tree)
		}
	}
	if err := os.RemoveAll(s.dir); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove the gate folder %s", s.dir)
	}
	if _, err := git(cleanCtx, s.checkout, "worktree", "prune"); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot prune the worktrees of %s", s.checkout)
	}
}

// git runs git in dir and returns its trimmed output. Paths are never pathspec patterns.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitRaw(ctx, dir, args...)
	return strings.TrimSpace(out), err
}

func gitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--literal-pathspecs", "-c", "core.quotePath=false", "-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		cmdLabel := args[0]
		if args[0] == "worktree" && len(args) > 1 {
			cmdLabel = fmt.Sprintf("%s %s", args[0], args[1])
		}
		return "", fmt.Errorf("git %s: %s: %w", cmdLabel, strings.TrimSpace(stderr.String()), err)
	}
	return stdout.String(), nil
}
