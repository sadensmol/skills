package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// Keep records a message that is taken in; it is false when the message is recorded already.
func (r *IntakeRequest) Keep(ctx context.Context, m domain.TakenMessage, now time.Time) (bool, error) {
	return keepTaken(ctx, r.db, m, now)
}

// execer runs a statement on the store or inside a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func keepTaken(ctx context.Context, db execer, m domain.TakenMessage, now time.Time) (bool, error) {
	result, err := db.ExecContext(ctx, `
INSERT INTO taken_message (channel_id, ts, thread_ts, taken_at) VALUES (?, ?, ?, ?) ON CONFLICT (channel_id, ts) DO NOTHING`,
		m.ChannelID, m.TS, m.ThreadTS, formatTime(now))
	if err != nil {
		return false, fmt.Errorf("cannot record message %s in %s: %w", m.TS, m.ChannelID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("cannot count the rows of message %s in %s: %w", m.TS, m.ChannelID, err)
	}
	return rows > 0, nil
}

// Forget removes a message that is handled.
func (r *IntakeRequest) Forget(ctx context.Context, channelID, ts string) error {
	if _, err := r.db.ExecContext(ctx, `DELETE FROM taken_message WHERE channel_id = ? AND ts = ?`, channelID, ts); err != nil {
		return fmt.Errorf("cannot forget message %s in %s: %w", ts, channelID, err)
	}
	return nil
}

// Kept returns the messages that are not handled yet and were taken in since the time given, oldest first.
func (r *IntakeRequest) Kept(ctx context.Context, since time.Time) ([]domain.TakenMessage, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT channel_id, ts, thread_ts FROM taken_message WHERE taken_at >= ? ORDER BY taken_at, ts`, formatTime(since))
	if err != nil {
		return nil, fmt.Errorf("cannot list the messages that are not handled: %w", err)
	}
	defer rows.Close()
	var out []domain.TakenMessage
	for rows.Next() {
		var m domain.TakenMessage
		if err := rows.Scan(&m.ChannelID, &m.TS, &m.ThreadTS); err != nil {
			return nil, fmt.Errorf("cannot read a message that is not handled: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
