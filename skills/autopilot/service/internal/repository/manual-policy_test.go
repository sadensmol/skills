package repository_test

import (
	"encoding/json"
	"os"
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
