package repository_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
)

func TestManualPolicyAuditIsImmutableAndRetryable(t *testing.T) {
	t.Parallel()
	store := repository.NewManualPolicy(t.TempDir())
	audit := domain.ManualPolicyAudit{
		Change: domain.ManualPolicyChange{IssueKey: "ABC-123", Repo: "docs-site", SHA: strings.Repeat("a", 40), Reason: "Owner changed review delivery",
			Criteria: json.RawMessage(`{"criteria":[]}`), QA: json.RawMessage(`{"files":[]}`)},
		Receipt: strings.Repeat("b", 64), CreatedAt: time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC),
	}
	path, err := store.Save(audit)
	require.NoError(t, err)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	changed := audit
	changed.Change.Reason = "An unrelated action cannot reuse this receipt"
	_, err = store.Save(changed)
	require.ErrorContains(t, err, "different contents")
	audit.CreatedAt = audit.CreatedAt.Add(time.Hour)
	retried, err := store.Save(audit)
	require.NoError(t, err)
	require.Equal(t, path, retried)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, body)
}

func TestManualScopeProofUsesCompareAndSwapAndKeepsAutomatedColumns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := repository.Open(ctx, filepath.Join(t.TempDir(), repository.DBFileName))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	runs := repository.NewRun(db)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	run, err := runs.Create(ctx, domain.Run{IssueKey: "ABC-123", ChannelID: "channel", RequestTS: "thread", ThreadTS: "thread", Phase: "review", SessionID: "same-session", WorktreeBase: "/run/ABC-123"}, now)
	require.NoError(t, err)
	old := domain.RedBase{Repo: "app", BaseSHA: "base", TestsSHA: "tests", TestIDs: []string{"assertion-red"}, QAFiles: []string{"qa/test.go"}, CriteriaTests: []domain.CriterionTest{
		{ID: "T1", JUnitName: "suite.assertion", File: "qa/test.go", CriterionID: "AC1"},
		{ID: "R1", JUnitName: "suite.retained", File: "qa/old.go", CriterionID: "AC2", Proof: "retained", BaselineSHA: "original-baseline"},
		{CriterionID: "AC3", Requirement: "manual", Manual: "old human summary", ManualCases: map[string][]string{"happy": {"old human check"}}},
		{CriterionID: "AC4", Requirement: "pending", HasInputs: true},
	}}
	require.NoError(t, runs.SetRedBase(ctx, run.IssueKey, old, now))
	var base, tests, ids, files string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT red_base_sha, red_tests_sha, red_test_ids, red_qa_files FROM run_repo WHERE issue_key = ? AND repo = ?`, run.IssueKey, old.Repo).Scan(&base, &tests, &ids, &files))
	next := old
	next.CriteriaTests = append([]domain.CriterionTest(nil), old.CriteriaTests...)
	next.CriteriaTests[2].Manual = "corrected human summary"
	next.CriteriaTests[2].ManualCases = map[string][]string{"happy": {"corrected human check"}}
	next.ReProofs = []string{"source-bound metadata correction; no automated proof claim"}
	d := repository.ApplyManualPolicyData{Run: run, Previous: old, Next: next, Now: now.Add(time.Minute)}
	bad := d
	bad.Next.CriteriaTests = append([]domain.CriterionTest(nil), next.CriteriaTests...)
	bad.Next.CriteriaTests[0].JUnitName = "changed automated identity"
	require.Error(t, runs.ApplyManualPolicy(ctx, bad))
	require.NoError(t, runs.ApplyManualPolicy(ctx, d))
	var afterBase, afterTests, afterIDs, afterFiles string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT red_base_sha, red_tests_sha, red_test_ids, red_qa_files FROM run_repo WHERE issue_key = ? AND repo = ?`, run.IssueKey, old.Repo).Scan(&afterBase, &afterTests, &afterIDs, &afterFiles))
	require.Equal(t, base, afterBase)
	require.Equal(t, tests, afterTests)
	require.Equal(t, ids, afterIDs)
	require.Equal(t, files, afterFiles)
	require.Error(t, runs.ApplyManualPolicy(ctx, d), "the old proof preimage is consumed once")
	stored, err := runs.Repos(ctx, run.IssueKey)
	require.NoError(t, err)
	require.Equal(t, next.CriteriaTests, stored[0].RedCriteriaTests)
}
