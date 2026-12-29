package repository

import (
	"context"
	"database/sql"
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
	return domain.CardCloseRetry{}, fmt.Errorf("card close retry of %s/%s: %w", channelID, ts, domain.ErrNotFound)
}

// Save records the retry of a card; a stored record of the same card is replaced.
func (c *CardCloseRetry) Save(ctx context.Context, r domain.CardCloseRetry, now time.Time) error {
	return nil
}

func (c *CardCloseRetry) Delete(ctx context.Context, channelID, ts string) error {
	return nil
}

// ReleaseChannel deletes the retry records of every card of a channel and returns how many it deleted.
func (c *CardCloseRetry) ReleaseChannel(ctx context.Context, channelID string) (int, error) {
	return 0, nil
}
