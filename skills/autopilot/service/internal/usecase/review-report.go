package usecase

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const reviewReportLimit = 1 << 20

var reviewReportName = regexp.MustCompile(`^reviewer-([0-9]+)\.md$`)

// reviewReport holds the non-empty lines of each `### ` section of a reviewer report.
type reviewReport struct {
	sections map[string][]string
}

func parseReviewReport(body string) (reviewReport, error) {
	sections := map[string][]string{}
	section := ""
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if heading, ok := strings.CutPrefix(line, "### "); ok {
			section = strings.TrimSpace(heading)
			if _, exists := sections[section]; exists {
				return reviewReport{}, fmt.Errorf("duplicate section %q", section)
			}
			sections[section] = []string{}
			continue
		}
		if line != "" && section != "" {
			sections[section] = append(sections[section], line)
		}
	}
	return reviewReport{sections: sections}, nil
}

func (r reviewReport) first(section string) string {
	lines := r.sections[section]
	if len(lines) == 0 {
		return ""
	}
	return lines[0]
}

// repoLine is the first verdict line that names repo, without its list marker.
func (r reviewReport) repoLine(repo string) (string, bool) {
	prefix := fmt.Sprintf("%s at ", repo)
	for _, line := range r.sections["Verdict"] {
		line = strings.TrimPrefix(strings.TrimPrefix(line, "- "), "* ")
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix), true
		}
	}
	return "", false
}

func (r reviewReport) passed() bool {
	return r.first("Status") == "done" && r.first("Verdict") == "PASS" && strings.EqualFold(r.first("Blocking"), "none")
}

// passedAt is true for a finished PASS of repo at exactly sha with no blocking finding. A longer hex run after sha is
// another commit, so the SHA must end the line or be followed by a non-hex character.
func (r reviewReport) passedAt(repo, sha string) bool {
	if !r.passed() {
		return false
	}
	rest, ok := r.repoLine(repo)
	if !ok || sha == "" {
		return false
	}
	tail, ok := strings.CutPrefix(rest, sha)
	return ok && (tail == "" || !isHexDigit(tail[0]))
}

func isHexDigit(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

// newestReviewPassed reports whether the newest numbered reviewer report in runDir passed repo at sha. Reports are
// ordered by their number, so reviewer-10.md is newer than reviewer-9.md. A newer report that is not a clean PASS
// decides for every repo, whatever its repo line looks like, so an older PASS never hides it; only a clean PASS that
// does not name repo lets an older report decide.
func newestReviewPassed(runDir, repo, sha string) (bool, error) {
	reports, err := numberedReviewReports(runDir)
	if err != nil {
		return false, err
	}
	for _, path := range reports {
		body, err := readReviewReport(path)
		if err != nil {
			return false, err
		}
		report, err := parseReviewReport(body)
		if err != nil {
			return false, fmt.Errorf("cannot parse review report %s: %w", path, err)
		}
		if _, ok := report.repoLine(repo); ok || !report.passed() {
			return report.passedAt(repo, sha), nil
		}
	}
	return false, nil
}

// numberedReviewReports lists the reviewer-<N>.md files of runDir, the highest N first.
func numberedReviewReports(runDir string) ([]string, error) {
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return nil, fmt.Errorf("cannot list review reports in %s: %w", runDir, err)
	}
	type numbered struct {
		n    int
		name string
	}
	var reports []numbered
	for _, entry := range entries {
		match := reviewReportName.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		n, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		reports = append(reports, numbered{n: n, name: entry.Name()})
	}
	slices.SortFunc(reports, func(a, b numbered) int {
		if a.n != b.n {
			return b.n - a.n
		}
		return strings.Compare(b.name, a.name)
	})
	paths := make([]string, 0, len(reports))
	for _, r := range reports {
		paths = append(paths, filepath.Join(runDir, r.name))
	}
	return paths, nil
}

// readReviewReport reads a bounded regular file and refuses a symlink, so a run cannot point the check elsewhere.
func readReviewReport(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("cannot inspect review report %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() > reviewReportLimit {
		return "", fmt.Errorf("review report %s must be a regular file of at most %d bytes", path, reviewReportLimit)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("cannot open review report %s: %w", path, err)
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, reviewReportLimit+1))
	if err != nil {
		return "", fmt.Errorf("cannot read review report %s: %w", path, err)
	}
	if len(body) > reviewReportLimit {
		return "", errors.New("review report exceeds the size limit")
	}
	return string(body), nil
}
