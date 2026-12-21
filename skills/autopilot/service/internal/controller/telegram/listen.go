package controllertelegram

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/telegram"
)

// Message is one text message of an allowed sender in a mapped chat.
type Message struct {
	Chat   domain.TelegramChat
	ID     int64
	UserID int64
	Text   string
	// Quote is the text of the message this one replies to; it is empty for a message that replies to none.
	Quote string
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
	AllowedUserIDs []int64
	Chats          []domain.TelegramChat
	Intake         IIntake
}

// Handler gates updates to the allowed senders and the mapped chats, then runs the work in the background.
type Handler struct {
	allowedUserIDs []int64
	chats          []domain.TelegramChat
	intake         IIntake
	background     context.Context
	pending        sync.WaitGroup
}

// NewHandler takes background as the parent of the work that outlives a poll.
func NewHandler(background context.Context, d HandlerData) *Handler {
	return &Handler{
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

// Update takes one update: a text message of an allowed sender in a mapped chat goes to the intake.
func (h *Handler) Update(ctx context.Context, u telegram.Update) {
}

// Listen polls the updates and hands each to h until ctx ends; a failed poll waits by backoff and tries again.
func Listen(ctx context.Context, updates IUpdates, h *Handler, backoff Backoff) error {
	<-ctx.Done()
	return nil
}
