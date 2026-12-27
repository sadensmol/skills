package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

const documentReviewEventColumns = `review_id, kind, issue_key, repo, sha, content_sha256, snapshot_sha256, source, evidence, created_at`

type DocumentReviewEvent struct {
	db *sql.DB
}

func NewDocumentReviewEvent(db *sql.DB) *DocumentReviewEvent {
	return &DocumentReviewEvent{db: db}
}

// Add records an event once; adding the same event again succeeds, a different one for the same review and kind fails.
// A review has one opened and one approved event, and one equivalent-head event per commit.
func (e *DocumentReviewEvent) Add(ctx context.Context, event domain.DocumentReviewEvent) error {
	result, err := e.db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO document_review_event (%s) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, documentReviewEventColumns),
		event.ReviewID, event.Kind, event.IssueKey, event.Repo, event.SHA, event.ContentSHA256, event.SnapshotSHA256, event.Source, event.Evidence, event.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("cannot record document review event %s of %s: %w", event.Kind, event.ReviewID, err)
	}
	added, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("cannot confirm document review event %s of %s: %w", event.Kind, event.ReviewID, err)
	}
	if added == 1 {
		return nil
	}
	var stored domain.DocumentReviewEvent
	if event.Kind == domain.ReviewEquivalentHead {
		stored, err = e.FindEquivalentHead(ctx, event.ReviewID, event.SHA)
	} else {
		stored, err = e.Find(ctx, event.ReviewID, event.Kind)
	}
	if err != nil {
		return fmt.Errorf("cannot compare with the recorded %s event of %s: %w", event.Kind, event.ReviewID, err)
	}
	if stored.IssueKey != event.IssueKey || stored.Repo != event.Repo || stored.SHA != event.SHA || stored.ContentSHA256 != event.ContentSHA256 || stored.SnapshotSHA256 != event.SnapshotSHA256 {
		return fmt.Errorf("document review %s already has a different %s event", event.ReviewID, event.Kind)
	}
	return nil
}

// Find reads the opened or approved event of a review, or domain.ErrNotFound.
func (e *DocumentReviewEvent) Find(ctx context.Context, reviewID string, kind domain.ReviewEventKind) (domain.DocumentReviewEvent, error) {
	return e.scan(e.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT %s FROM document_review_event WHERE review_id = ? AND kind = ? AND kind <> ?`, documentReviewEventColumns), reviewID, kind, domain.ReviewEquivalentHead), reviewID, kind)
}

// FindEquivalentHead reads the event that binds the review to the newer commit sha, or domain.ErrNotFound.
func (e *DocumentReviewEvent) FindEquivalentHead(ctx context.Context, reviewID, sha string) (domain.DocumentReviewEvent, error) {
	return e.scan(e.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT %s FROM document_review_event WHERE review_id = ? AND kind = ? AND sha = ?`, documentReviewEventColumns), reviewID, domain.ReviewEquivalentHead, sha), reviewID, domain.ReviewEquivalentHead)
}

func (e *DocumentReviewEvent) scan(row *sql.Row, reviewID string, kind domain.ReviewEventKind) (domain.DocumentReviewEvent, error) {
	var event domain.DocumentReviewEvent
	var created string
	err := row.Scan(&event.ReviewID, &event.Kind, &event.IssueKey, &event.Repo, &event.SHA, &event.ContentSHA256, &event.SnapshotSHA256, &event.Source, &event.Evidence, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DocumentReviewEvent{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.DocumentReviewEvent{}, fmt.Errorf("cannot read document review event %s of %s: %w", kind, reviewID, err)
	}
	if event.CreatedAt, err = parseTime(created); err != nil {
		return domain.DocumentReviewEvent{}, fmt.Errorf("cannot read the time of document review event %s of %s: %w", kind, reviewID, err)
	}
	return event, nil
}
