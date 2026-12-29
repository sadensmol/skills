package domain

import "time"

type CheckStatus string

const (
	CheckPass          CheckStatus = "pass"
	CheckFail          CheckStatus = "fail"
	CheckNotApplicable CheckStatus = "n/a"
	CheckDiagnostic    CheckStatus = "diagnostic"
	CheckCouldNotRun   CheckStatus = "could-not-run"
)

type CheckResult struct {
	Name   string      `json:"name"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail,omitempty"`
}

// Verdict is the gate's result for one repo at one SHA. Manual lists the criteria a human must check at the PR;
// RedReProofs lists every red re-proof with the QA test files it changed, for the owner to read at the PR.
// MergeParent is set only on the light gate of a catch-up merge: the gated first parent whose review covers it.
type Verdict struct {
	IssueKey    IssueKey
	Repo        string
	SHA         string
	MergeParent string `json:",omitempty"`
	Checks      []CheckResult
	Manual      []string
	RedReProofs []string
	CreatedAt   time.Time
}

// Passed is true when the verdict has checks and every one passed, had nothing to measure, or was diagnostic.
func (v Verdict) Passed() bool {
	for _, c := range v.Checks {
		if c.Status != CheckPass && c.Status != CheckNotApplicable && c.Status != CheckDiagnostic {
			return false
		}
	}
	return len(v.Checks) > 0
}
