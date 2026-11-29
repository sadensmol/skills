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

// QATests is run/qa-tests.json: the repo-relative files that QA's tests live in.
type QATests struct {
	Files []string `json:"files"`
}

// ErrQATestsMissing means run/qa-tests.json does not exist.
var ErrQATestsMissing = errors.New("run/qa-tests.json is missing: QA must write it (`{\"files\":[]}` when it has no test files)")

// LoadQATests reads the QA test files of a run, normalised like zones. A missing file is ErrQATestsMissing, so
// ownership never silently turns off. Every entry must be a clean repo-relative file path.
func LoadQATests(base string) ([]string, error) {
	path := filepath.Join(RunFolder(base), qaTestsFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrQATestsMissing
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	var q QATests
	if err := json.Unmarshal(data, &q); err != nil {
		return nil, fmt.Errorf("cannot parse %s: %w", path, err)
	}
	files := make([]string, 0, len(q.Files))
	for _, f := range q.Files {
		n := normalize(f)
		if !cleanFilePath(n) {
			return nil, fmt.Errorf("%s: entry %q is not a clean repo-relative file path (no directory, glob, '..', '.', empty segment or leading '/')", path, f)
		}
		files = append(files, n)
	}
	return files, nil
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
func QAOwnershipProblems(c Criteria, qaFiles []string) []string {
	var problems []string
	for _, cr := range c.Criteria {
		for _, t := range cr.Tests {
			if t.File == "" {
				continue
			}
			if !slices.ContainsFunc(qaFiles, func(f string) bool { return SameFile(f, t.File) }) {
				problems = append(problems, fmt.Sprintf("%s: test %s file %q is not a QA test file in run/qa-tests.json", cr.ID, t.ID, t.File))
			}
		}
	}
	return problems
}
