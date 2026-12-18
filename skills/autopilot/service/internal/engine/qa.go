package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	qaTestsFile   = "qa-tests.json"
	runFolderName = "run"
)

// RunFolder is the folder of a run's files, inside the run's worktree base.
func RunFolder(base string) string {
	return filepath.Join(base, runFolderName)
}

type QATest struct {
	File string `json:"file"`
	Name string `json:"name"`
}

type QATests struct {
	Files              []string `json:"files"`
	SupplementaryFiles []string `json:"supplementary_files,omitempty"`
	Tests              []QATest `json:"tests,omitempty"`
	SupplementaryTests []QATest `json:"supplementary_tests,omitempty"`
}

// ErrQATestsMissing means run/qa-tests.json does not exist.
var ErrQATestsMissing = errors.New("run/qa-tests.json is missing: QA must write it (`{\"files\":[]}` when it has no test files)")

// supplementary tests need the implementation, so re-proofs must not transplant them.
func LoadQATests(base string) ([]string, error) {
	q, err := LoadQATestManifest(base)
	if err != nil {
		return nil, err
	}
	return q.Files, nil
}

func LoadQATestManifest(base string) (QATests, error) {
	path := filepath.Join(RunFolder(base), qaTestsFile)
	return loadQATestManifest(path)
}

func loadQATestManifest(path string) (QATests, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return QATests{}, ErrQATestsMissing
	}
	if err != nil {
		return QATests{}, fmt.Errorf("cannot read %s: %w", path, err)
	}
	var q QATests
	if err := json.Unmarshal(data, &q); err != nil {
		return QATests{}, fmt.Errorf("cannot parse %s: %w", path, err)
	}
	for _, files := range [][]string{q.Files, q.SupplementaryFiles} {
		for i, f := range files {
			n := normalize(f)
			if !cleanFilePath(n) {
				return QATests{}, fmt.Errorf("%s: entry %q is not a clean repo-relative file path (no directory, glob, '..', '.', empty segment or leading '/')", path, f)
			}
			files[i] = n
		}
	}
	for _, f := range q.SupplementaryFiles {
		if slices.ContainsFunc(q.Files, func(q string) bool { return SameFile(q, f) }) {
			return QATests{}, fmt.Errorf("%s: file %q is in both files and supplementary_files", path, f)
		}
	}
	for _, list := range [][]QATest{q.Tests, q.SupplementaryTests} {
		for i, t := range list {
			n := normalize(t.File)
			if !cleanFilePath(n) {
				return QATests{}, fmt.Errorf("%s: entry %q is not a clean repo-relative file path (no directory, glob, '..', '.', empty segment or leading '/')", path, t.File)
			}
			name := strings.TrimSpace(t.Name)
			if name == "" {
				return QATests{}, fmt.Errorf("%s: test entry in %q has an empty name", path, n)
			}
			list[i] = QATest{File: n, Name: name}
		}
	}
	for _, t := range q.SupplementaryTests {
		if slices.ContainsFunc(q.Tests, func(r QATest) bool { return SameQATest(r, t) }) {
			return QATests{}, fmt.Errorf("%s: test %q in %q is in both tests and supplementary_tests", path, t.Name, t.File)
		}
		if slices.ContainsFunc(q.Files, func(f string) bool { return SameFile(f, t.File) }) {
			return QATests{}, fmt.Errorf("%s: file %q is in both files and supplementary_tests", path, t.File)
		}
	}
	for _, t := range q.Tests {
		if slices.ContainsFunc(q.SupplementaryFiles, func(f string) bool { return SameFile(f, t.File) }) {
			return QATests{}, fmt.Errorf("%s: file %q is in both supplementary_files and tests", path, t.File)
		}
	}
	return q, nil
}

func cleanFilePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "*?[") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// SameFile reports whether two repo-relative paths name one file: normalised and ignoring case.
func SameFile(a, b string) bool {
	return strings.EqualFold(normalize(a), normalize(b))
}

func SameQATest(a, b QATest) bool {
	return SameFile(a.File, b.File) && a.Name == b.Name
}

func (q QATests) AllOwnedFiles() []string {
	var files []string
	add := func(f string) {
		if !slices.ContainsFunc(files, func(existing string) bool { return SameFile(existing, f) }) {
			files = append(files, f)
		}
	}
	for _, f := range q.Files {
		add(f)
	}
	for _, f := range q.SupplementaryFiles {
		add(f)
	}
	for _, t := range q.Tests {
		add(t.File)
	}
	for _, t := range q.SupplementaryTests {
		add(t.File)
	}
	return files
}

func (q QATests) TestsForFile(file string) []QATest {
	var out []QATest
	for _, t := range q.Tests {
		if SameFile(t.File, file) {
			out = append(out, t)
		}
	}
	for _, t := range q.SupplementaryTests {
		if SameFile(t.File, file) {
			out = append(out, t)
		}
	}
	return out
}

func ValidateQATestsExist(repo string, qa QATests) []string {
	var problems []string
	for _, t := range append(slices.Clone(qa.Tests), qa.SupplementaryTests...) {
		body, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(t.File)))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("cannot read owned QA test file %s: %v", t.File, err))
			continue
		}
		if _, err := ExtractTest(t.File, string(body), t.Name); err != nil {
			problems = append(problems, fmt.Sprintf("owned QA test %q in %s: %v", t.Name, t.File, err))
		}
	}
	return problems
}

// QAOwnershipProblems refuses every test whose file or test name is not owned by QA, so a builder's test cannot
// prove a criterion. Paths compare normalised and ignoring case (macOS file systems do).
func QAOwnershipProblems(c Criteria, qa QATests) []string {
	var problems []string
	for _, cr := range c.Criteria {
		for _, t := range cr.Tests {
			if t.File == "" {
				continue
			}
			files := qa.Files
			if t.Proof == "retained" || t.Proof == "fixture" {
				files = append(slices.Clone(files), qa.SupplementaryFiles...)
			}
			if slices.ContainsFunc(files, func(f string) bool { return SameFile(f, t.File) }) {
				continue
			}
			if t.Proof != "fixture" {
				perTests := qa.Tests
				if t.Proof == "retained" {
					perTests = append(slices.Clone(perTests), qa.SupplementaryTests...)
				}
				if slices.ContainsFunc(perTests, func(qt QATest) bool {
					return SameFile(qt.File, t.File) && TestMatchesJUnit(qt.Name, t.JUnitName)
				}) {
					continue
				}
			}
			problems = append(problems, fmt.Sprintf("%s: test %s file %q is not a QA test file in run/qa-tests.json", cr.ID, t.ID, t.File))
		}
	}
	return problems
}
