package controllertelegram

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/telegram"
)

const (
	// workTimeout bounds the work on one message, as for a Slack message.
	workTimeout = 10 * time.Minute
	// pollWait is how long one getUpdates call waits for a message.
	pollWait = 50 * time.Second
)

// Message is one text message or voice note of an allowed sender in a mapped chat.
type Message struct {
	Chat   domain.TelegramChat
	ID     int64
	UserID int64
	Text   string
	// Quote is the text of the message this one replies to, when an allowed sender or the bot wrote it; it is empty
	// for a message that replies to none, and for a reply to another person's or another bot's message.
	Quote string
	// QuoteFromBot is true when the bot itself wrote the quoted message: often its own question to the owner.
	QuoteFromBot bool
	// VoiceFileID is the file id of the message's voice note, empty for a text message; Text then holds its caption.
	VoiceFileID   string
	VoiceMimeType string
}

// IIntake takes the kept Telegram messages.
type IIntake interface {
	TelegramRequest(ctx context.Context, m Message) error
}

// IUpdates is the part of the Bot API client that Listen uses.
type IUpdates interface {
	Updates(ctx context.Context, offset int64, wait time.Duration) ([]telegram.Update, error)
}

// Backoff is the pause after a failed poll: First after the first failure, doubling up to Max.
type Backoff struct {
	First time.Duration
	Max   time.Duration
}

// DefaultBackoff is the pause of the service.
var DefaultBackoff = Backoff{First: time.Second, Max: time.Minute}

type HandlerData struct {
	// BotUserID is the user id of the bot itself, from getMe; zero drops every quote of a bot message.
	BotUserID      int64
	AllowedUserIDs []int64
	Chats          []domain.TelegramChat
	Intake         IIntake
}

// Handler gates updates to the allowed senders and the mapped chats, then runs the work in the background.
type Handler struct {
	botUserID      int64
	allowedUserIDs []int64
	chats          []domain.TelegramChat
	intake         IIntake
	background     context.Context
	pending        sync.WaitGroup
}

// NewHandler takes background as the parent of the work that outlives a poll.
func NewHandler(background context.Context, d HandlerData) *Handler {
	return &Handler{
		botUserID:      d.BotUserID,
		allowedUserIDs: slices.Clone(d.AllowedUserIDs),
		chats:          slices.Clone(d.Chats),
		intake:         d.Intake,
		background:     background,
	}
}

// Wait blocks until all work started by updates has finished.
func (h *Handler) Wait() {
	h.pending.Wait()
}

// Update takes one update: a text message or a voice note of an allowed sender in a mapped chat goes to the intake.
// Any other update is dropped without a reply, so a stranger learns nothing of the bot; a forwarded message is dropped
// too, as its words are not the sender's own.
func (h *Handler) Update(ctx context.Context, u telegram.Update) {
	m := u.Message
	if m == nil || m.From == nil || m.From.IsBot || (m.Text == "" && m.Voice == nil) || m.ForwardOrigin != nil ||
		!slices.Contains(h.allowedUserIDs, m.From.ID) || !slices.Contains(h.chats, domain.TelegramChat(m.Chat.ID)) {
		log.Ctx(ctx).Debug().Msgf("telegram update %d dropped", u.UpdateID)
		return
	}
	taken := Message{Chat: domain.TelegramChat(m.Chat.ID), ID: m.MessageID, UserID: m.From.ID, Text: m.Text}
	if m.Voice != nil {
		taken.Text, taken.VoiceFileID, taken.VoiceMimeType = m.Caption, m.Voice.FileID, m.Voice.MimeType
	}
	if quoted := m.ReplyToMessage; quoted != nil && quoted.From != nil && quoted.ForwardOrigin == nil {
		switch {
		case h.botUserID != 0 && quoted.From.ID == h.botUserID:
			taken.Quote, taken.QuoteFromBot = quoted.Text, true
		case !quoted.From.IsBot && slices.Contains(h.allowedUserIDs, quoted.From.ID):
			taken.Quote = quoted.Text
		}
	}
	h.pending.Go(func() {
		workCtx, cancel := context.WithTimeout(h.background, workTimeout)
		defer cancel()
		if err := h.intake.TelegramRequest(workCtx, taken); err != nil {
			log.Ctx(workCtx).Error().Err(err).Msgf("cannot handle telegram message %d in chat %d", taken.ID, taken.Chat)
		}
	})
}

// Listen polls the updates and hands each to h until ctx ends; a failed poll waits by backoff and tries again. It
// confirms each update with the offset of the next poll, so Telegram keeps an update that was not polled past.
func Listen(ctx context.Context, updates IUpdates, h *Handler, backoff Backoff) error {
	var offset int64
	pause := backoff.First
	for {
		got, err := updates.Updates(ctx, offset, pollWait)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			wait := pause
			var refused *telegram.APIError
			if errors.As(err, &refused) && refused.RetryAfter > wait {
				wait = refused.RetryAfter
			}
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot read telegram updates: next try in %s", wait)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			pause = min(2*pause, backoff.Max)
			continue
		}
		pause = backoff.First
		for _, u := range got {
			offset = max(offset, u.UpdateID+1)
			h.Update(ctx, u)
		}
	}
}
