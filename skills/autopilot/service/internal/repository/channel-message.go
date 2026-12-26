package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// ChannelMessage keeps the owner messages of channels that have no API to read a message again, such as WhatsApp.
type ChannelMessage struct {
	db *sql.DB
}

func NewChannelMessage(db *sql.DB) *ChannelMessage {
	return &ChannelMessage{db: db}
}

type storedFile struct {
	Name     string `json:"name"`
	Mimetype string `json:"mimetype"`
	URL      string `json:"url"`
}

// Save stores the message once; it reports false when the message is stored already.
func (r *ChannelMessage) Save(ctx context.Context, m domain.ChannelMessage) (bool, error) {
	return saveMessage(ctx, r.db, m)
}

// SaveAndKeep stores the message and keeps it for a restart in one transaction, so a retry finds both rows or
// neither; it reports false, and keeps nothing again, when the message is stored already.
func (r *ChannelMessage) SaveAndKeep(ctx context.Context, m domain.ChannelMessage) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("cannot take message %s in %s: %w", m.TS, m.ChannelID, err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after the commit
	fresh, err := saveMessage(ctx, tx, m)
	if err != nil || !fresh {
		return false, err
	}
	if _, err := keepTaken(ctx, tx, domain.TakenMessage{ChannelID: string(m.ChannelID), TS: m.TS}, m.TakenAt); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("cannot take message %s in %s: %w", m.TS, m.ChannelID, err)
	}
	return true, nil
}

func saveMessage(ctx context.Context, db execer, m domain.ChannelMessage) (bool, error) {
	files := make([]storedFile, 0, len(m.Files))
	for _, f := range m.Files {
		files = append(files, storedFile{Name: f.Name, Mimetype: f.Mimetype, URL: f.URL})
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return false, fmt.Errorf("cannot encode the files of message %s in %s: %w", m.TS, m.ChannelID, err)
	}
	result, err := db.ExecContext(ctx, `
INSERT INTO channel_message (channel_id, ts, user_id, text, files, taken_at) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (channel_id, ts) DO NOTHING`, string(m.ChannelID), m.TS, m.UserID, m.Text, string(raw), formatTime(m.TakenAt))
	if err != nil {
		return false, fmt.Errorf("cannot store message %s in %s: %w", m.TS, m.ChannelID, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("cannot count the rows of message %s in %s: %w", m.TS, m.ChannelID, err)
	}
	return rows > 0, nil
}

// Find returns a stored message, or domain.ErrNotFound.
func (r *ChannelMessage) Find(ctx context.Context, channelID domain.ChannelID, ts string) (domain.ChannelMessage, error) {
	var (
		m              domain.ChannelMessage
		files, takenAt string
	)
	err := r.db.QueryRowContext(ctx, `SELECT user_id, text, files, taken_at FROM channel_message WHERE channel_id = ? AND ts = ?`,
		string(channelID), ts).Scan(&m.UserID, &m.Text, &files, &takenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ChannelMessage{}, fmt.Errorf("message %s in %s: %w", ts, channelID, domain.ErrNotFound)
	}
	if err != nil {
		return domain.ChannelMessage{}, fmt.Errorf("cannot read message %s in %s: %w", ts, channelID, err)
	}
	var stored []storedFile
	if err := json.Unmarshal([]byte(files), &stored); err != nil {
		return domain.ChannelMessage{}, fmt.Errorf("cannot decode the files of message %s in %s: %w", ts, channelID, err)
	}
	for _, f := range stored {
		m.Files = append(m.Files, domain.ChannelFile{Name: f.Name, Mimetype: f.Mimetype, URL: f.URL})
	}
	if m.TakenAt, err = parseTime(takenAt); err != nil {
		return domain.ChannelMessage{}, err
	}
	m.ChannelID, m.TS = channelID, ts
	return m, nil
}

// LastTakenAt is when the newest message of the channel was taken; zero when it has none.
func (r *ChannelMessage) LastTakenAt(ctx context.Context, channelID domain.ChannelID) (time.Time, error) {
	var last sql.NullString
	if err := r.db.QueryRowContext(ctx, `SELECT MAX(taken_at) FROM channel_message WHERE channel_id = ?`, string(channelID)).Scan(&last); err != nil {
		return time.Time{}, fmt.Errorf("cannot read the last message time of %s: %w", channelID, err)
	}
	return parseOptionalTime(last)
}
