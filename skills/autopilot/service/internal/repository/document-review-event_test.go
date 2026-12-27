package repository_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
)

const (
	eventReviewID = "5f0c2a8e-3f7b-4d6a-9b1e-2c4d6e8f0a1b"
	eventIssueKey = domain.IssueKey("ABC-123")
	eventRepo     = "docs-site"
)

func openEventDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := repository.Open(context.Background(), filepath.Join(t.TempDir(), repository.DBFileName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func reviewEvent(kind domain.ReviewEventKind, sha string) domain.DocumentReviewEvent {
	event := domain.DocumentReviewEvent{ReviewID: eventReviewID, Kind: kind, IssueKey: eventIssueKey, Repo: eventRepo, SHA: sha,
		ContentSHA256: strings.Repeat("c", 64), CreatedAt: time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)}
	switch kind {
	case domain.ReviewOpened:
		event.SnapshotSHA256 = strings.Repeat("d", 64)
	case domain.ReviewApproved:
		event.Source, event.Evidence = domain.ApprovedByButton, "UOWNER"
	}
	return event
}

func findEvent(t *testing.T, events *repository.DocumentReviewEvent, kind domain.ReviewEventKind, sha string) domain.DocumentReviewEvent {
	t.Helper()
	var stored domain.DocumentReviewEvent
	var err error
	if kind == domain.ReviewEquivalentHead {
		stored, err = events.FindEquivalentHead(context.Background(), eventReviewID, sha)
	} else {
		stored, err = events.Find(context.Background(), eventReviewID, kind)
	}
	require.NoError(t, err)
	return stored
}

func TestDocumentReviewEventAddKeepsTheFirstEventAndRefusesADifferentOne(t *testing.T) {
	t.Parallel()
	for _, kind := range []domain.ReviewEventKind{domain.ReviewOpened, domain.ReviewApproved, domain.ReviewEquivalentHead} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			events := repository.NewDocumentReviewEvent(openEventDB(t))
			sha := strings.Repeat("a", 40)
			first := reviewEvent(kind, sha)
			require.NoError(t, events.Add(context.Background(), first))

			again := first
			again.CreatedAt = first.CreatedAt.Add(time.Hour)
			require.NoError(t, events.Add(context.Background(), again), "recording the same event again succeeds")

			for name, change := range map[string]func(*domain.DocumentReviewEvent){
				"other content":   func(e *domain.DocumentReviewEvent) { e.ContentSHA256 = strings.Repeat("e", 64) },
				"other snapshots": func(e *domain.DocumentReviewEvent) { e.SnapshotSHA256 = strings.Repeat("f", 64) },
				"other run":       func(e *domain.DocumentReviewEvent) { e.IssueKey = "ABC-999" },
				"other repo":      func(e *domain.DocumentReviewEvent) { e.Repo = "other-repo" },
			} {
				different := first
				change(&different)
				require.Error(t, events.Add(context.Background(), different), "a different %s event with %s is refused", kind, name)
			}
			if kind != domain.ReviewEquivalentHead {
				moved := first
				moved.SHA = strings.Repeat("b", 40)
				require.Error(t, events.Add(context.Background(), moved), "a second %s event for another commit is refused", kind)
			}

			stored := findEvent(t, events, kind, sha)
			require.Equal(t, first.ContentSHA256, stored.ContentSHA256)
			require.Equal(t, first.SnapshotSHA256, stored.SnapshotSHA256)
			require.Equal(t, first.IssueKey, stored.IssueKey)
			require.Equal(t, first.Repo, stored.Repo)
			require.Equal(t, first.SHA, stored.SHA)
			require.True(t, first.CreatedAt.Equal(stored.CreatedAt))
		})
	}
}

func TestDocumentReviewEventReadAndWriteFailuresAreErrorsNotMissingRecords(t *testing.T) {
	t.Parallel()
	t.Run("a closed database", func(t *testing.T) {
		t.Parallel()
		db := openEventDB(t)
		events := repository.NewDocumentReviewEvent(db)
		require.NoError(t, db.Close())

		require.Error(t, events.Add(context.Background(), reviewEvent(domain.ReviewApproved, strings.Repeat("a", 40))))
		_, err := events.Find(context.Background(), eventReviewID, domain.ReviewApproved)
		require.Error(t, err)
		require.NotErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("a recorded event with an unreadable time", func(t *testing.T) {
		t.Parallel()
		db := openEventDB(t)
		_, err := db.Exec(`INSERT INTO document_review_event (review_id, kind, issue_key, repo, sha, content_sha256, snapshot_sha256, source, evidence, created_at) VALUES (?, 'approved', ?, ?, ?, ?, '', 'slack-button', 'UOWNER', 'not a time')`,
			eventReviewID, eventIssueKey, eventRepo, strings.Repeat("a", 40), strings.Repeat("c", 64))
		require.NoError(t, err)

		_, err = repository.NewDocumentReviewEvent(db).Find(context.Background(), eventReviewID, domain.ReviewApproved)

		require.Error(t, err)
		require.NotErrorIs(t, err, domain.ErrNotFound)
	})
}
