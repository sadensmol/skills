package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

type Wait struct {
	db *sql.DB
}

func NewWait(db *sql.DB) *Wait {
	return &Wait{db: db}
}

// Create records a waiting issue; a repeated key opens its wait again.
func (r *Wait) Create(ctx context.Context, w domain.Wait, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO issue_wait (issue_key, channel_id, thread_ts, after_keys, created_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (issue_key) DO UPDATE SET channel_id = excluded.channel_id, thread_ts = excluded.thread_ts,
    after_keys = excluded.after_keys, created_at = excluded.created_at, ended_at = NULL`,
		w.IssueKey, w.ChannelID, w.ThreadTS, joinKeys(w.After), formatTime(now))
	if err != nil {
		return fmt.Errorf("cannot record the wait of %s: %w", w.IssueKey, err)
	}
	return nil
}

// ListOpen lists the waits that did not end, the oldest first.
func (r *Wait) ListOpen(ctx context.Context) ([]domain.Wait, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT issue_key, channel_id, thread_ts, after_keys, created_at FROM issue_wait WHERE ended_at IS NULL ORDER BY created_at, issue_key`)
	if err != nil {
		return nil, fmt.Errorf("cannot list the waits: %w", err)
	}
	defer rows.Close()
	waits := []domain.Wait{}
	for rows.Next() {
		var w domain.Wait
		var after, created string
		if err := rows.Scan(&w.IssueKey, &w.ChannelID, &w.ThreadTS, &after, &created); err != nil {
			return nil, fmt.Errorf("cannot read a wait: %w", err)
		}
		w.After = splitKeys(after)
		if w.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		waits = append(waits, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list the waits: %w", err)
	}
	return waits, nil
}

// End ends the open wait of the issue; it is false when the issue has no open wait.
func (r *Wait) End(ctx context.Context, key domain.IssueKey, now time.Time) (bool, error) {
	result, err := r.db.ExecContext(ctx, `UPDATE issue_wait SET ended_at = ? WHERE issue_key = ? AND ended_at IS NULL`,
		formatTime(now), key)
	if err != nil {
		return false, fmt.Errorf("cannot end the wait of %s: %w", key, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("cannot count the ended waits of %s: %w", key, err)
	}
	return n > 0, nil
}

func joinKeys(keys []domain.IssueKey) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, string(k))
	}
	return strings.Join(parts, ",")
}

func splitKeys(s string) []domain.IssueKey {
	keys := []domain.IssueKey{}
	for _, part := range strings.Split(s, ",") {
		if part != "" {
			keys = append(keys, domain.IssueKey(part))
		}
	}
	return keys
}
