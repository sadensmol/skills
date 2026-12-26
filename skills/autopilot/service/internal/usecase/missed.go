package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	// missedWindow is how old a missed message may be: an older one is no news to the owner any more.
	missedWindow = 24 * time.Hour
	// missedMargin goes back before the last record: a dead connection is noticed late.
	missedMargin = 5 * time.Minute
	// missedSettle is the time that the events of a new connection get, so a message that Slack sends again now is not
	// taken in twice.
	missedSettle = 10 * time.Second
	// missedWork bounds the handling of one message.
	missedWork = 10 * time.Minute
	// missedAudit is the pause between two checks that a live connection still hears every message: Slack can keep a
	// connection open and send no events on it.
	missedAudit = time.Minute
)

// IMissedSlack reads what people sent.
type IMissedSlack interface {
	SentSince(ctx context.Context, channelID string, since time.Time) ([]slackpost.SentMessage, error)
}

// IMissedRequests finds the messages that the service took in.
type IMissedRequests interface {
	Find(ctx context.Context, channelID, requestTS string) (domain.IntakeRequest, error)
	Kept(ctx context.Context, since time.Time) ([]domain.TakenMessage, error)
}

// IMissedIntake takes in a message as if it arrived now.
type IMissedIntake interface {
	NewRequest(ctx context.Context, m controllerslack.Message) error
	ThreadReply(ctx context.Context, m controllerslack.Message) error
}

type MissedData struct {
	Slack      IMissedSlack
	Requests   IMissedRequests
	Intake     IMissedIntake
	ChannelIDs []string
	// File records when the service last listened to Slack; it outlives the service.
	File string
	Tick time.Duration
	Now  func() time.Time
}

// Missed takes in the messages that people sent while the service did not listen to Slack: it was down, or its
// connection was. Slack never sends them again.
type Missed struct {
	d  MissedData
	mu sync.Mutex
	// connectedAt is zero while there is no connection.
	connectedAt time.Time
	// caughtUp is true once the messages from before this connection are taken in.
	caughtUp bool
	// audited is when the last check of the live connection ended.
	audited time.Time
	// live holds when each message that arrived as an event arrived, by channel and ts.
	live map[string]time.Time
	deaf chan struct{}
}

func NewMissed(d MissedData) *Missed {
	return &Missed{d: d, live: map[string]time.Time{}, deaf: make(chan struct{}, 1)}
}

// Heard records a message that arrived as an event, so an audit never counts it as missed.
func (m *Missed) Heard(channelID, ts string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.d.Now()
	for key, at := range m.live {
		if now.Sub(at) > missedWindow {
			delete(m.live, key)
		}
	}
	m.live[channelID+"|"+ts] = now
}

// Deaf tells when the live connection missed a message, so it is dialed again.
func (m *Missed) Deaf() <-chan struct{} {
	return m.deaf
}

func (m *Missed) Connected() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.connectedAt, m.caughtUp = m.d.Now(), false
}

func (m *Missed) Lost() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.connectedAt = time.Time{}
}

// Run looks each tick until the context ends.
func (m *Missed) Run(ctx context.Context) {
	ticker := time.NewTicker(m.d.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.Look(ctx); err != nil {
				log.Error().Ctx(ctx).Err(err).Msg("cannot take in the messages sent while the service did not listen to Slack")
			}
		}
	}
}

// Look takes in what a new connection missed, and each audit what a live connection missed; then it records that the
// service heard everything until now. A failure moves nothing, so the next look tries again.
func (m *Missed) Look(ctx context.Context) error {
	m.mu.Lock()
	connectedAt, caughtUp, audited := m.connectedAt, m.caughtUp, m.audited
	m.mu.Unlock()
	now := m.d.Now()
	if connectedAt.IsZero() || now.Sub(connectedAt) < missedSettle || (caughtUp && now.Sub(audited) < missedAudit) {
		return nil
	}
	heard, err := m.heard()
	if err != nil {
		return err
	}
	// a first start ever has nothing to catch up with
	if !heard.IsZero() {
		since := heard.Add(-missedMargin)
		if oldest := now.Add(-missedWindow); since.Before(oldest) {
			since = oldest
		}
		// a live connection gets its newest messages as events still
		until := now
		if caughtUp {
			until = now.Add(-missedSettle)
		}
		taken, err := m.take(ctx, since, until)
		if err != nil {
			return err
		}
		if caughtUp && taken > 0 {
			log.Warn().Ctx(ctx).Msgf("the slack connection missed %d message(s): it is dialed again", taken)
			select {
			case m.deaf <- struct{}{}:
			default:
			}
		}
	}
	m.mu.Lock()
	if m.connectedAt.Equal(connectedAt) {
		m.caughtUp, m.audited = true, now
	}
	m.mu.Unlock()
	if err := os.WriteFile(m.d.File, []byte(now.UTC().Format(time.RFC3339)), 0o600); err != nil {
		return fmt.Errorf("cannot record that the service listens to Slack: %w", err)
	}
	return nil
}

func (m *Missed) heard() (time.Time, error) {
	body, err := os.ReadFile(m.d.File)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("cannot read when the service last listened to Slack: %w", err)
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(body)))
	if err != nil {
		// a file that a crash cut: the whole window is read, and a message that was taken in is skipped
		return m.d.Now().Add(-missedWindow), nil
	}
	return at, nil
}

// take takes in the unknown messages sent from since to until, and tells how many.
func (m *Missed) take(ctx context.Context, since, until time.Time) (int, error) {
	kept, err := m.d.Requests.Kept(ctx, since)
	if err != nil {
		return 0, err
	}
	taken := 0
	inWork := map[string]bool{}
	for _, k := range kept {
		inWork[k.ChannelID+"|"+k.TS] = true
	}
	m.mu.Lock()
	for key := range m.live {
		inWork[key] = true
	}
	m.mu.Unlock()
	for _, channelID := range m.d.ChannelIDs {
		sent, err := m.d.Slack.SentSince(ctx, channelID, since)
		if err != nil {
			return 0, err
		}
		for _, s := range sent {
			if s.Seen || inWork[channelID+"|"+s.TS] {
				continue
			}
			if at, err := slackTime(s.TS); err == nil && at.After(until) {
				continue
			}
			if s.ThreadTS == "" {
				_, err := m.d.Requests.Find(ctx, channelID, s.TS)
				if err == nil {
					continue
				}
				if !errors.Is(err, domain.ErrNotFound) {
					return 0, fmt.Errorf("cannot find the request of message %s: %w", s.TS, err)
				}
			}
			taken++
			log.Warn().Ctx(ctx).Msgf("message %s in %s arrived while the service did not listen: it is taken in now", s.TS, channelID)
			if err := m.handle(ctx, channelID, s); err != nil {
				log.Error().Ctx(ctx).Err(err).Msgf("cannot handle missed message %s in %s", s.TS, channelID)
			}
		}
	}
	return taken, nil
}

func (m *Missed) handle(ctx context.Context, channelID string, s slackpost.SentMessage) error {
	ctx, cancel := context.WithTimeout(ctx, missedWork)
	defer cancel()
	msg := readMessage(channelID, s.TS, s.Message)
	if s.ThreadTS == "" {
		return m.d.Intake.NewRequest(ctx, msg)
	}
	msg.ThreadTS = s.ThreadTS
	return m.d.Intake.ThreadReply(ctx, msg)
}
