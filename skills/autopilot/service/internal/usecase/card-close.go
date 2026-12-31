package usecase

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

// ErrCardCloseHeld is the result of a card close that waits for its pause or was given up: Slack was not called.
var ErrCardCloseHeld = errors.New("the card close is held")

// cardCloseRecordTimeout bounds the retry record write, which must outlive a close that ran out of its own deadline.
const cardCloseRecordTimeout = 5 * time.Second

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
	d        CardClosesData
	mu       sync.Mutex
	inFlight map[slackpost.CardLocation]struct{}
}

func NewCardCloses(d CardClosesData) *CardCloses {
	return &CardCloses{d: d, inFlight: map[slackpost.CardLocation]struct{}{}}
}

func (c *CardCloses) Close(ctx context.Context, location slackpost.CardLocation, close func(context.Context) error) error {
	card := slackpost.CardLocation{ChannelID: location.ChannelID, TS: location.TS}
	if !c.begin(card) {
		return fmt.Errorf("%w: card %s in channel %s is being closed already", ErrCardCloseHeld, location.TS, location.ChannelID)
	}
	defer c.end(card)
	now := c.d.Now()
	record, err := c.d.Retries.Find(ctx, location.ChannelID, location.TS)
	found := err == nil
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("cannot read the close retries of card %s: %w", location.TS, err)
	}
	if found && record.Held(now) {
		if !record.Abandoned() {
			return fmt.Errorf("%w: card %s in channel %s retries at %s", ErrCardCloseHeld, location.TS, location.ChannelID,
				record.NextAttemptAt.UTC().Format(time.RFC3339))
		}
		if record.ReportedAt.IsZero() && !now.Before(record.NextAttemptAt) {
			c.report(ctx, record, now)
		}
		return fmt.Errorf("%w: card %s in channel %s was given up after %d failures", ErrCardCloseHeld, location.TS,
			location.ChannelID, record.Failures)
	}
	closeErr := close(ctx)
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cardCloseRecordTimeout)
	defer cancel()
	if closeErr == nil {
		if found {
			if err := c.d.Retries.Delete(recordCtx, location.ChannelID, location.TS); err != nil {
				log.Error().Ctx(ctx).Err(err).Msgf("cannot clear the close retries of the closed card %s in channel %s", location.TS, location.ChannelID)
			}
		}
		return nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("card %s close was canceled: %w", location.TS, closeErr)
	}
	if !found {
		record = domain.CardCloseRetry{ChannelID: location.ChannelID, ThreadTS: location.ThreadTS, TS: location.TS}
	}
	record = record.Failed(now)
	if err := c.d.Retries.Save(recordCtx, record, now); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot record failure %d of the close of card %s in channel %s", record.Failures, location.TS, location.ChannelID)
	}
	if record.Abandoned() {
		log.Warn().Ctx(ctx).Err(closeErr).Msgf("the Slack card %s in channel %s (thread %s) failed to close %d times; the service stopped retrying it",
			record.TS, record.ChannelID, record.ThreadTS, record.Failures)
		c.report(recordCtx, record, now)
	}
	return fmt.Errorf("card %s close failed %d time(s): %w", location.TS, record.Failures, closeErr)
}

func (c *CardCloses) Release(ctx context.Context, channelID string) (int, error) {
	n, err := c.d.Retries.ReleaseChannel(ctx, channelID)
	if err != nil {
		return 0, fmt.Errorf("cannot release the held cards of channel %s: %w", channelID, err)
	}
	return n, nil
}

func (c *CardCloses) begin(card slackpost.CardLocation) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, busy := c.inFlight[card]; busy {
		return false
	}
	c.inFlight[card] = struct{}{}
	return true
}

func (c *CardCloses) end(card slackpost.CardLocation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.inFlight, card)
}

// report sends the give-up fault once; a refused send is tried again only after domain.CardCloseMaxPause.
func (c *CardCloses) report(ctx context.Context, r domain.CardCloseRetry, now time.Time) {
	line := fmt.Sprintf("autopilot fault: the Slack card %s in channel %s (thread %s) failed to close %d times; the service "+
		"stopped retrying and left the card as it is. Find the run of that thread, run autopilot cards-reconcile <KEY> --diagnose, "+
		"fix the cause, then run autopilot cards-reconcile <KEY> to retry its held cards.", r.TS, r.ChannelID, r.ThreadTS, r.Failures)
	if err := c.d.Control.Send(ctx, "", line); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot send the give-up fault of card %s in channel %s; retrying in %s", r.TS, r.ChannelID, domain.CardCloseMaxPause)
		r.NextAttemptAt = now.Add(domain.CardCloseMaxPause)
	} else {
		r.ReportedAt = now
	}
	if err := c.d.Retries.Save(ctx, r, now); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot record the give-up fault of card %s in channel %s", r.TS, r.ChannelID)
	}
}
