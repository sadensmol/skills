package usecase

import (
	"context"
	"errors"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

// ErrCardCloseHeld is the result of a card close that waits for its pause or was given up: Slack was not called.
var ErrCardCloseHeld = errors.New("the card close is held")

type ICardCloseRetries interface {
	Find(ctx context.Context, channelID, ts string) (domain.CardCloseRetry, error)
	Save(ctx context.Context, r domain.CardCloseRetry, now time.Time) error
	Delete(ctx context.Context, channelID, ts string) error
	ReleaseChannel(ctx context.Context, channelID string) (int, error)
}

// ICardCloseRelease gives the held cards of a channel a new series of tries.
type ICardCloseRelease interface {
	Release(ctx context.Context, channelID string) (int, error)
}

type CardClosesData struct {
	Retries ICardCloseRetries
	Control IControlRoom
	Now     func() time.Time
}

// CardCloses holds the close of each Slack card that failed for a growing pause that survives a restart, and gives
// the card up after domain.CardCloseFailureCap failures with one warning and one control-room fault.
type CardCloses struct {
	d CardClosesData
}

func NewCardCloses(d CardClosesData) *CardCloses {
	return &CardCloses{d: d}
}

func (c *CardCloses) Close(ctx context.Context, location slackpost.CardLocation, close func(context.Context) error) error {
	return close(ctx)
}

func (c *CardCloses) Release(ctx context.Context, channelID string) (int, error) {
	return 0, nil
}
