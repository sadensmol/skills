package repository

import (
	"context"
	"database/sql"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ChannelMessage struct {
	db *sql.DB
}

func NewChannelMessage(db *sql.DB) *ChannelMessage {
	return &ChannelMessage{db: db}
}

// Save stores the message once; it reports false when the message is stored already.
func (r *ChannelMessage) Save(ctx context.Context, m domain.ChannelMessage) (bool, error) {
	return false, nil
}

func (r *ChannelMessage) Find(ctx context.Context, channelID domain.ChannelID, ts string) (domain.ChannelMessage, error) {
	return domain.ChannelMessage{}, nil
}

// LastTakenAt is when the newest message of the channel was taken; zero when it has none.
func (r *ChannelMessage) LastTakenAt(ctx context.Context, channelID domain.ChannelID) (time.Time, error) {
	return time.Time{}, nil
}
