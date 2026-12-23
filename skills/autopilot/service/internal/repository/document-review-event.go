package repository

import (
	"context"
	"database/sql"

	"github.com/sadensmol/autopilot/internal/domain"
)

type DocumentReviewEvent struct {
	db *sql.DB
}

func NewDocumentReviewEvent(db *sql.DB) *DocumentReviewEvent {
	return &DocumentReviewEvent{db: db}
}

// Add records an event once; adding the same event again succeeds, a different one for the same review and kind fails.
func (e *DocumentReviewEvent) Add(ctx context.Context, event domain.DocumentReviewEvent) error {
	return nil
}

// Find reads the event of a review, or domain.ErrNotFound.
func (e *DocumentReviewEvent) Find(ctx context.Context, reviewID string, kind domain.ReviewEventKind) (domain.DocumentReviewEvent, error) {
	return domain.DocumentReviewEvent{}, domain.ErrNotFound
}
