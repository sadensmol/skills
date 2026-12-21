package controllerwhatsapp

import (
	"context"
	"net/http"
	"time"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
)

// Path is where Meta calls the webhook.
const Path = "/webhooks/whatsapp"

type IMessageStore interface {
	Save(ctx context.Context, m domain.ChannelMessage) (bool, error)
}

type ITakenStore interface {
	Keep(ctx context.Context, m domain.TakenMessage, now time.Time) (bool, error)
}

// IIntake takes an owner message as a top-level request, as the Slack handler hands it.
type IIntake interface {
	NewRequest(ctx context.Context, m controllerslack.Message) error
}

// INotices tells the group why a message did nothing.
type INotices interface {
	Thread(ctx context.Context, channelID, threadTS, text string) error
}

type HandlerData struct {
	AppSecret         string
	VerifyToken       string
	PhoneNumberID     string
	BusinessAccountID string
	OwnerUserID       string
	GroupIDs          []string
	Messages          IMessageStore
	Taken             ITakenStore
	Intake            IIntake
	Notices           INotices
	Now               func() time.Time
}

// Handler serves the WhatsApp webhook: the subscription check and the signed message calls.
type Handler struct {
	d          HandlerData
	background context.Context
}

// NewHandler takes background as the parent of the work that outlives the reply to Meta.
func NewHandler(background context.Context, d HandlerData) *Handler {
	return &Handler{d: d, background: background}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
}

// Wait blocks until all work started by calls has finished.
func (h *Handler) Wait() {
}
