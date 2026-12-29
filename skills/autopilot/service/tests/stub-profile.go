package tests

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sadensmol/autopilot/internal/gate"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

// StubProfile is a test profile whose commands write prepared reports. It reads the checkout it runs in:
//   - every *_test.stub file holds lines "<classname> <name> <rule>"; a rule is pass, fail, error, skip,
//     needs:<path> (passes when path exists, else an assertion failure) or compiles-with:<path>
//     (passes when path exists, else an error, as a test that does not compile), panic-unless:<path>
//     (passes when path exists, else a failure whose output holds a panic) or raise-unless:<path>:<Exception>
//     (passes when path exists, else a failure whose message is "<Exception>: boom"), or flaky (passes in the first
//     test run of a checkout, fails in a later one);
//   - .stub/coverage.xml is the Cobertura report the test run writes;
//   - .stub/coverage-files lists the files the coverage report holds; a *.code file is the stub's code file;
//   - .stub/diff-cover.json {"lines","missing","percent"} is what diff coverage reports;
//   - .stub/mutation.json {"killed","survived","invalid"} is what the mutation tool reports;
//   - .stub/mutation-timeout makes the mutation run hit its time box;
//   - .stub/probe-fails makes the tool probe fail, as a failed download does;
//   - .stub/sleep makes the test run wait until its context ends;
//   - a file that holds two lines "declare <name> …" of one name does not compile: the run reports no testcase;
//   - a testcase rule builds-with:<path> passes when path exists, else the run does not report that testcase, as
//     a test package that needs an API the checkout lacks;
//   - a testcase rule needs-unbuilt-with:<path>:<api> passes when path exists, else the run does not report that
//     testcase when api exists, else it is an assertion failure, as a test package whose stub does not implement an
//     api that the checkout added.
type StubProfile struct {
	mu            sync.Mutex
	compareRefs   []string
	mutationFiles [][]string
	mutationDirs  []profile.Dirs
	testRuns      map[string]int
	testOuts      []string
	// outsBeforeMutation are the test report folders that existed when the first mutation run started.
	outsBeforeMutation []string
	delays             map[string]time.Duration
}

// DelayTests makes every test run whose report folder is named out take d, or stop when its context ends first.
func (p *StubProfile) DelayTests(out string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.delays == nil {
		p.delays = map[string]time.Duration{}
	}
	p.delays[out] = d
}

// StubTestDuration is how long every stub test run reports it took.
const StubTestDuration = 7 * time.Second

// MutationDirs are the folders and inputs of each mutation run.
func (p *StubProfile) MutationDirs() []profile.Dirs {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]profile.Dirs(nil), p.mutationDirs...)
}

// OutsBeforeMutation are the test report folders written before the first mutation run.
func (p *StubProfile) OutsBeforeMutation() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.outsBeforeMutation...)
}

func (p *StubProfile) Detect(_ string, overrides map[string]string) (gate.Detected, error) {
	var critical []string
	if raw := strings.TrimSpace(overrides["critical_modules"]); raw != "" {
		for _, tok := range strings.Split(raw, ",") {
			if t := strings.TrimSpace(tok); t != "" {
				critical = append(critical, t)
			}
		}
	}
	return gate.Detected{
		Profile:         p,
		Language:        profile.LanguageGo,
		Floors:          profile.DefaultFloors,
		CriticalModules: critical,
		SkipMarkers:     []*regexp.Regexp{regexp.MustCompile(`\.` + `Skip` + `(f|Now)?\(`)},
	}, nil
}

// CompareRefs are the refs diff coverage was asked to compare against, in call order.
func (p *StubProfile) CompareRefs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.compareRefs...)
}

// TestOuts are the names of the report folders of the test runs, in call order.
func (p *StubProfile) TestOuts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.testOuts...)
}

// MutationFiles are the file lists the mutation runs got, in call order.
func (p *StubProfile) MutationFiles() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]string(nil), p.mutationFiles...)
}

func (p *StubProfile) Probe(_ context.Context, d profile.Dirs) error {
	if stubExists(d.Repo, ".stub/probe-fails") {
		return &profile.CouldNotRunError{Step: "probe stub-tool 1.0", Err: errors.New("download failed")}
	}
	return nil
}

func (p *StubProfile) Validate(_ context.Context, d profile.Dirs) error {
	broken, err := stubRedeclares(d.Repo)
	if err != nil {
		return fmt.Errorf("cannot inspect candidate declarations: %w", err)
	}
	if broken {
		return errors.New("candidate declarations do not compile")
	}
	return nil
}

type stubJUnitCase struct {
	Classname string    `xml:"classname,attr"`
	Name      string    `xml:"name,attr"`
	Failure   *stubNote `xml:"failure"`
	Error     *stubNote `xml:"error"`
	Skipped   *stubNote `xml:"skipped"`
}

type stubNote struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

type stubSuite struct {
	XMLName xml.Name        `xml:"testsuite"`
	Name    string          `xml:"name,attr"`
	Cases   []stubJUnitCase `xml:"testcase"`
}

type stubSuites struct {
	XMLName xml.Name    `xml:"testsuites"`
	Suites  []stubSuite `xml:"testsuite"`
}

// CountTests is Tests: the stub has no coverage to skip.
func (p *StubProfile) CountTests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	return p.Tests(ctx, d)
}

// FolderTests runs only the *_test.stub files that sit directly in folders, relative to the checkout.
func (p *StubProfile) FolderTests(ctx context.Context, d profile.Dirs, folders []string) (profile.TestRun, error) {
	found := false
	for _, folder := range folders {
		matches, err := filepath.Glob(filepath.Join(d.Repo, filepath.FromSlash(folder), "*_test.stub"))
		if err != nil {
			return profile.TestRun{}, err
		}
		found = found || len(matches) > 0
	}
	if !found {
		return profile.TestRun{}, profile.ErrNoTests
	}
	return p.tests(ctx, d, folders)
}

func (p *StubProfile) Tests(ctx context.Context, d profile.Dirs) (profile.TestRun, error) {
	return p.tests(ctx, d, nil)
}

// tests runs the *_test.stub files of the checkout, or only those directly in folders when folders is set.
func (p *StubProfile) tests(ctx context.Context, d profile.Dirs, folders []string) (profile.TestRun, error) {
	if stubExists(d.Repo, ".stub/sleep") {
		<-ctx.Done()
		return profile.TestRun{}, &profile.CouldNotRunError{Step: "test command", Err: fmt.Errorf("command stopped: %w", ctx.Err())}
	}
	p.mu.Lock()
	delay := p.delays[filepath.Base(d.Out)]
	p.mu.Unlock()
	if delay > 0 {
		select {
		case <-ctx.Done():
			return profile.TestRun{}, &profile.CouldNotRunError{Step: "test command", Err: fmt.Errorf("command stopped: %w", ctx.Err())}
		case <-time.After(delay):
		}
	}
	p.mu.Lock()
	if p.testRuns == nil {
		p.testRuns = map[string]int{}
	}
	again := p.testRuns[d.Repo] > 0
	p.testRuns[d.Repo]++
	p.testOuts = append(p.testOuts, filepath.Base(d.Out))
	p.mu.Unlock()
	cases, err := stubCases(d.Repo, again, folders)
	if err != nil {
		return profile.TestRun{}, err
	}
	exit := 0
	for _, c := range cases {
		if c.Failure != nil || c.Error != nil {
			exit = 1
		}
	}
	body, err := xml.Marshal(stubSuites{Suites: []stubSuite{{Name: "stub", Cases: cases}}})
	if err != nil {
		return profile.TestRun{}, err
	}
	run := profile.TestRun{ExitCode: exit, JUnit: filepath.Join(d.Out, "junit.xml"), Duration: StubTestDuration}
	if err := os.WriteFile(run.JUnit, body, 0o644); err != nil {
		return profile.TestRun{}, err
	}
	if cobertura, err := os.ReadFile(filepath.Join(d.Repo, ".stub", "coverage.xml")); err == nil {
		run.Coverage = filepath.Join(d.Out, "coverage.xml")
		if err := os.WriteFile(run.Coverage, cobertura, 0o644); err != nil {
			return profile.TestRun{}, err
		}
	}
	return run, nil
}

// stubCases reads the testcases of the checkout, or only of the files directly in folders when folders is set; again
// is true for a later test run of the checkout.
func stubCases(repo string, again bool, folders []string) ([]stubJUnitCase, error) {
	if broken, err := stubRedeclares(repo); err != nil || broken {
		return nil, err
	}
	var cases []stubJUnitCase
	err := filepath.WalkDir(repo, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() && e.Name() == ".git" {
			return filepath.SkipDir
		}
		if e.IsDir() || !strings.HasSuffix(path, "_test.stub") {
			return nil
		}
		if rel, err := filepath.Rel(repo, filepath.Dir(path)); folders != nil && (err != nil || !slices.Contains(folders, filepath.ToSlash(rel))) {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close() //nolint:errcheck // a read-only fixture file
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) != 3 {
				continue
			}
			rule := fields[2]
			if rest, ok := strings.CutPrefix(rule, "needs-unbuilt-with:"); ok {
				need, api, _ := strings.Cut(rest, ":")
				if !stubExists(repo, need) && stubExists(repo, api) {
					continue
				}
				rule = fmt.Sprintf("needs:%s", need)
			}
			if need, ok := strings.CutPrefix(rule, "builds-with:"); ok {
				if !stubExists(repo, need) {
					continue
				}
				rule = "pass"
			}
			if rule == "flaky" && again {
				rule = "fail"
			}
			cases = append(cases, stubCase(repo, fields[0], fields[1], rule))
		}
		return scanner.Err()
	})
	return cases, err
}

func stubCase(repo, classname, name, rule string) stubJUnitCase {
	c := stubJUnitCase{Classname: classname, Name: name}
	kind, rest, _ := strings.Cut(rule, ":")
	path, exception, _ := strings.Cut(rest, ":")
	switch {
	case kind == "panic-unless" && !stubExists(repo, path):
		c.Failure = &stubNote{Message: "Failed", Body: "=== RUN Test\npanic: runtime error: invalid memory address [recovered]\n"}
	case kind == "raise-unless" && !stubExists(repo, path):
		c.Failure = &stubNote{Message: fmt.Sprintf("%s: boom", exception)}
	case kind == "fail", kind == "needs" && !stubExists(repo, path):
		c.Failure = &stubNote{Message: "expected 3, got 0"}
	case kind == "error", kind == "compiles-with" && !stubExists(repo, path):
		c.Error = &stubNote{Message: "undefined: Add"}
	case kind == "skip":
		c.Skipped = &stubNote{Message: "skipped"}
	}
	return c
}

func (p *StubProfile) DiffCoverage(_ context.Context, d profile.Dirs, coverage, compareRef string) (profile.DiffCoverage, error) {
	p.mu.Lock()
	p.compareRefs = append(p.compareRefs, compareRef)
	p.mu.Unlock()
	if coverage == "" {
		return profile.DiffCoverage{}, &profile.CouldNotRunError{Step: "diff coverage", Err: errors.New("the test run wrote no coverage report")}
	}
	var out struct {
		Lines   int     `json:"lines"`
		Missing int     `json:"missing"`
		Percent float64 `json:"percent"`
	}
	if err := stubJSON(d.Repo, ".stub/diff-cover.json", &out); err != nil {
		return profile.DiffCoverage{}, err
	}
	result := profile.DiffCoverage{Status: profile.StatusMeasured, Lines: out.Lines, Missing: out.Missing, Percent: out.Percent}
	if out.Lines == 0 {
		result.Status = profile.StatusNotApplicable
	}
	return result, nil
}

func (p *StubProfile) Mutation(ctx context.Context, d profile.Dirs, files []string) (profile.Mutation, error) {
	p.mu.Lock()
	if p.mutationFiles == nil {
		p.outsBeforeMutation = append([]string(nil), p.testOuts...)
	}
	p.mutationFiles = append(p.mutationFiles, append([]string(nil), files...))
	p.mutationDirs = append(p.mutationDirs, d)
	p.mu.Unlock()
	if stubExists(d.Repo, ".stub/mutation-slow") {
		select {
		case <-ctx.Done():
			return profile.Mutation{}, fmt.Errorf("mutation stopped: %w", ctx.Err())
		case <-time.After(1500 * time.Millisecond):
		}
	}
	if stubExists(d.Repo, ".stub/mutation-timeout") {
		return profile.Mutation{Status: profile.StatusTimeBoxHit, Killed: 5, TimeBox: profile.DefaultFloors.MutationTimeout}, nil
	}
	var out struct {
		Killed   int `json:"killed"`
		Survived int `json:"survived"`
		Invalid  int `json:"invalid"`
	}
	if err := stubJSON(d.Repo, ".stub/mutation.json", &out); err != nil {
		return profile.Mutation{}, err
	}
	m := profile.Mutation{Status: profile.StatusMeasured, Killed: out.Killed, Survived: out.Survived, Invalid: out.Invalid}
	if out.Killed+out.Survived+out.Invalid == 0 {
		m.Status = profile.StatusNotApplicable
	}
	return m, nil
}

func (p *StubProfile) TestID(_ string, c profile.JUnitCase) string {
	return fmt.Sprintf("%s.%s", c.Classname, c.Name)
}

// stubRedeclares tells whether a file of repo declares one name twice, as a merge that keeps both sides can.
func stubRedeclares(repo string) (bool, error) {
	broken := false
	err := filepath.WalkDir(repo, func(path string, e fs.DirEntry, err error) error {
		if err != nil || broken {
			return err
		}
		if e.IsDir() {
			if e.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, line := range strings.Split(string(body), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 || fields[0] != "declare" {
				continue
			}
			if seen[fields[1]] {
				broken = true
				return nil
			}
			seen[fields[1]] = true
		}
		return nil
	})
	return broken, err
}

func stubExists(repo, rel string) bool {
	_, err := os.Stat(filepath.Join(repo, rel))
	return err == nil
}

// stubJSON leaves into unchanged when the file does not exist.
func stubJSON(repo, rel string, into any) error {
	body, err := os.ReadFile(filepath.Join(repo, rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(body, into)
}

var stubRaised = regexp.MustCompile(`^\w+(Error|Exception):`)

// AssertionFailure treats a panic or a raised exception other than AssertionError as an error.
func (p *StubProfile) AssertionFailure(f profile.Failure) bool {
	if strings.Contains(f.Body, "panic:") {
		return false
	}
	return strings.HasPrefix(f.Message, "AssertionError") || !stubRaised.MatchString(f.Message)
}

// UnreportedCode lists the *.code files among files that .stub/coverage-files does not name.
func (p *StubProfile) UnreportedCode(d profile.Dirs, _ string, files []string) ([]string, error) {
	listed := map[string]bool{}
	if body, err := os.ReadFile(filepath.Join(d.Repo, ".stub", "coverage-files")); err == nil {
		for _, f := range strings.Fields(string(body)) {
			listed[f] = true
		}
	}
	var missing []string
	for _, f := range files {
		if strings.HasSuffix(f, ".code") && !listed[f] {
			missing = append(missing, f)
		}
	}
	return missing, nil
}

func (p *StubProfile) Parent(profile.JUnitCase) (profile.JUnitCase, bool) {
	return profile.JUnitCase{}, false
}
