package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

type CardCloseRetry struct {
	db *sql.DB
}

func NewCardCloseRetry(db *sql.DB) *CardCloseRetry {
	return &CardCloseRetry{db: db}
}

func (c *CardCloseRetry) Find(ctx context.Context, channelID, ts string) (domain.CardCloseRetry, error) {
	r := domain.CardCloseRetry{ChannelID: channelID, TS: ts}
	var nextAttemptAt string
	var abandonedAt, reportedAt sql.NullString
	err := c.db.QueryRowContext(ctx, `
SELECT thread_ts, failures, next_attempt_at, abandoned_at, reported_at FROM card_close_retry WHERE channel_id = ? AND ts = ?`,
		channelID, ts).Scan(&r.ThreadTS, &r.Failures, &nextAttemptAt, &abandonedAt, &reportedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CardCloseRetry{}, fmt.Errorf("card close retry of %s/%s: %w", channelID, ts, domain.ErrNotFound)
	}
	if err != nil {
		return domain.CardCloseRetry{}, fmt.Errorf("cannot find the card close retry of %s/%s: %w", channelID, ts, err)
	}
	if r.NextAttemptAt, err = parseTime(nextAttemptAt); err != nil {
		return domain.CardCloseRetry{}, err
	}
	if r.AbandonedAt, err = parseOptionalTime(abandonedAt); err != nil {
		return domain.CardCloseRetry{}, err
	}
	if r.ReportedAt, err = parseOptionalTime(reportedAt); err != nil {
		return domain.CardCloseRetry{}, err
	}
	return r, nil
}

// Save records the retry of a card; a stored record of the same card is replaced.
func (c *CardCloseRetry) Save(ctx context.Context, r domain.CardCloseRetry, now time.Time) error {
	_, err := c.db.ExecContext(ctx, `
INSERT INTO card_close_retry (channel_id, ts, thread_ts, failures, next_attempt_at, abandoned_at, reported_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (channel_id, ts) DO UPDATE SET thread_ts = excluded.thread_ts, failures = excluded.failures,
    next_attempt_at = excluded.next_attempt_at, abandoned_at = excluded.abandoned_at, reported_at = excluded.reported_at,
    updated_at = excluded.updated_at`,
		r.ChannelID, r.TS, r.ThreadTS, r.Failures, formatTime(r.NextAttemptAt), formatOptionalTime(r.AbandonedAt),
		formatOptionalTime(r.ReportedAt), formatTime(now))
	if err != nil {
		return fmt.Errorf("cannot record the card close retry of %s/%s: %w", r.ChannelID, r.TS, err)
	}
	return nil
}

func (c *CardCloseRetry) Delete(ctx context.Context, channelID, ts string) error {
	if _, err := c.db.ExecContext(ctx, `DELETE FROM card_close_retry WHERE channel_id = ? AND ts = ?`, channelID, ts); err != nil {
		return fmt.Errorf("cannot delete the card close retry of %s/%s: %w", channelID, ts, err)
	}
	return nil
}

// ReleaseChannel deletes the retry records of every card of a channel and returns how many it deleted.
func (c *CardCloseRetry) ReleaseChannel(ctx context.Context, channelID string) (int, error) {
	result, err := c.db.ExecContext(ctx, `DELETE FROM card_close_retry WHERE channel_id = ?`, channelID)
	if err != nil {
		return 0, fmt.Errorf("cannot release the card close retries of channel %s: %w", channelID, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("cannot count the released card close retries of channel %s: %w", channelID, err)
	}
	return int(n), nil
}
