package transcript

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ReviewData struct {
	Generation string
	Run domain.Run
	Report string
	Repo string
	SHA string
	Verdict string
}

func (a Activity) VerifyReview(ctx context.Context, d ReviewData) (domain.NativeAudit, error) {
	if d.Verdict != "PASS" && d.Verdict != "FAIL" { return domain.NativeAudit{}, errors.New("review requires PASS or FAIL") }
	body, err := auditBytes(d.Report)
	if err != nil { return domain.NativeAudit{}, err }
	sections := map[string][]string{}
	section := ""
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "### ") {
			section = strings.TrimPrefix(line, "### ")
			if _, exists := sections[section]; exists { return domain.NativeAudit{}, errors.New("review has duplicate sections") }
			sections[section] = []string{}
			continue
		}
		if line != "" && section != "" { sections[section] = append(sections[section], line) }
	}
	status := strings.Join(sections["Status"], "\n")
	if status != "done" && !(d.Verdict == "FAIL" && strings.HasPrefix(status, "blocked:")) { return domain.NativeAudit{}, errors.New("review lacks a completed verdict") }
	verdict:=sections["Verdict"]
	if len(verdict)>1 { verdict[1]=strings.TrimPrefix(verdict[1],"- ") } // reviewers often write the repo line as a list item
	if len(verdict)<2 || verdict[0]!=d.Verdict || verdict[1]!=fmt.Sprintf("%s at %s",d.Repo,d.SHA) { return domain.NativeAudit{}, errors.New("review must finish normally at the exact repo and SHA") }
	if len(verdict)>2 {
		if len(verdict)!=3 || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(d.Generation) || verdict[2]!=fmt.Sprintf("Generation: `%s`.",d.Generation) { return domain.NativeAudit{}, errors.New("review has unexpected or mismatched verdict metadata") }
	}
	for _, name := range []string{"Summary", "Earlier findings", "Blocking", "Completion", "Follow-ups"} {
		if len(sections[name]) == 0 { return domain.NativeAudit{}, errors.New("normal full review sections are incomplete") }
	}
	blocking:=sections["Blocking"]
	none:=strings.EqualFold(blocking[0],"none")
	if d.Verdict=="FAIL" && none { return domain.NativeAudit{}, errors.New("failed review must identify blocking findings") }
	if d.Verdict=="PASS" {
		if !none { return domain.NativeAudit{}, errors.New("passing review still has blocking findings") }
		for _,line:=range blocking[1:] {
			plain:=regexp.MustCompile(`(?i)^No (?:new )?(?:verified )?P0 or P1 findings? arises?\b`).ReplaceAllString(line,"")
			if strings.ContainsAny(line[:1],"-*+#>|`") || regexp.MustCompile(`^\d+[.)]\s`).MatchString(line) || regexp.MustCompile(`(?i)\b(P[01]|B[0-9]+|OPEN|UNRESOLVED|BLOCKED|PASS|FAIL|BLOCKERS?|BLOCKING)\b`).MatchString(plain) { return domain.NativeAudit{}, errors.New("passing review has contradictory blocking content") }
		}
	}
	input := nativeAuditData{run:d.Run, role:"autopilot-reviewer", report:d.Report, body:body, outcome:d.Verdict, repo:d.Repo, sha:d.SHA}
	return a.nativeAudit(ctx, input)
}

func nativeAuditVerdict(text string, d nativeAuditData, marker string) bool {
	if d.outcome == "" { return auditVerdict(text, marker) }
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for len(lines) > 0 && (strings.TrimSpace(lines[0]) == "" || strings.HasPrefix(strings.TrimSpace(lines[0]), ">")) { lines = lines[1:] }
	plain := strings.Join(lines, "\n")
	relative, err := filepath.Rel(realPath(d.run.WorktreeBase), d.report)
	if err != nil || relative == ".." || strings.HasPrefix(relative, fmt.Sprintf("..%s", string(filepath.Separator))) { return false }
	if len(lines) == 0 || len(lines) > 10 || !strings.Contains(plain, d.sha) || (!strings.Contains(plain, d.report) && !strings.Contains(plain, filepath.ToSlash(relative))) { return false }
	verdicts := regexp.MustCompile(`\b(PASS|FAIL)\b`).FindAllString(plain, -1)
	return len(verdicts) == 1 && verdicts[0] == d.outcome && (d.outcome == "FAIL" || !regexp.MustCompile(`(?i)\bblocked\b`).MatchString(plain))
}
