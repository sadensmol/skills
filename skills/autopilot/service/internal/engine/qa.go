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

// QAOwnershipProblems refuses every test whose file is not one of QA's test files, so a builder's test cannot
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
			if !slices.ContainsFunc(files, func(f string) bool { return SameFile(f, t.File) }) {
				problems = append(problems, fmt.Sprintf("%s: test %s file %q is not a QA test file in run/qa-tests.json", cr.ID, t.ID, t.File))
			}
		}
	}
	return problems
}
