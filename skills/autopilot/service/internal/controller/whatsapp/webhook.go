package controllerwhatsapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	// Path is where Meta calls the webhook.
	Path = "/webhooks/whatsapp"
	// maxBody is the largest webhook call Meta sends.
	maxBody     = 3 << 20
	workTimeout = 10 * time.Minute
	// voiceName names the audio file of a voice note, so intake takes it as voice.
	voiceName       = "voice.ogg"
	unsupportedText = "Only text and voice messages work here."
	messagesField   = "messages"
	// participantsField carries the join requests of a group that needs approval.
	participantsField = "group_participants_update"
	joinRequestType   = "group_join_request_created"
	signaturePrefix   = "sha256="
)

type IMessageStore interface {
	Save(ctx context.Context, m domain.ChannelMessage) (bool, error)
}

// IKeepingStore is a message store that also keeps the message for a restart in the same write, so a retry of Meta
// finds both records or neither. The handler uses it when Messages has it.
type IKeepingStore interface {
	SaveAndKeep(ctx context.Context, m domain.ChannelMessage) (bool, error)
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

// IJoinApprover approves a join request of a group.
type IJoinApprover interface {
	ApproveJoinRequest(ctx context.Context, groupID, requestID string) error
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
	// Joins approves the owner's join requests; nil approves none.
	Joins IJoinApprover
	Now   func() time.Time
}

// Handler serves the WhatsApp webhook: the subscription check and the signed message calls.
type Handler struct {
	d          HandlerData
	background context.Context
	pending    sync.WaitGroup
}

// NewHandler takes background as the parent of the work that outlives the reply to Meta.
func NewHandler(background context.Context, d HandlerData) *Handler {
	return &Handler{d: d, background: background}
}

// Wait blocks until all work started by calls has finished.
func (h *Handler) Wait() {
	h.pending.Wait()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.subscribe(w, r)
	case http.MethodPost:
		h.receive(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *Handler) subscribe(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	token := q.Get("hub.verify_token")
	if q.Get("hub.mode") != "subscribe" || h.d.VerifyToken == "" ||
		subtle.ConstantTimeCompare([]byte(token), []byte(h.d.VerifyToken)) != 1 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	if _, err := io.WriteString(w, q.Get("hub.challenge")); err != nil {
		log.Warn().Err(err).Msg("cannot answer the WhatsApp subscription check")
	}
}

// call is the part of a webhook call that intake reads.
type call struct {
	Entry []struct {
		ID      string `json:"id"`
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Metadata struct {
					PhoneNumberID string `json:"phone_number_id"`
				} `json:"metadata"`
				Messages []message    `json:"messages"`
				Groups   []groupEvent `json:"groups"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

type message struct {
	GroupID    string `json:"group_id"`
	FromUserID string `json:"from_user_id"`
	ID         string `json:"id"`
	Type       string `json:"type"`
	Text       struct {
		Body string `json:"body"`
	} `json:"text"`
	Audio struct {
		ID       string `json:"id"`
		MimeType string `json:"mime_type"`
	} `json:"audio"`
}

// groupEvent is a participant change of a group; a join request names its requester by user_id.
type groupEvent struct {
	GroupID       string `json:"group_id"`
	Type          string `json:"type"`
	JoinRequestID string `json:"join_request_id"`
	UserID        string `json:"user_id"`
}

// taken is an accepted message and what happens to it after the reply.
type taken struct {
	msg         controllerslack.Message
	unsupported bool
}

func (h *Handler) receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(body) > maxBody {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	if !h.signed(body, r.Header.Get("X-Hub-Signature-256")) {
		log.Warn().Msg("refused a WhatsApp webhook call with a bad signature")
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var c call
	if err := json.Unmarshal(body, &c); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var work []taken
	for _, m := range h.ownerMessages(c) {
		t, fresh, err := h.take(r.Context(), m)
		if err != nil {
			log.Error().Err(err).Msgf("cannot take WhatsApp message %s of group %s: Meta sends it again", m.ID, m.GroupID)
			w.WriteHeader(http.StatusInternalServerError)
			// the retry finds the messages taken before this one stored, so it hands them over only now
			h.dispatch(work)
			return
		}
		if fresh {
			work = append(work, t)
		}
	}
	w.WriteHeader(http.StatusOK)
	h.dispatch(work)
	for _, j := range h.ownerJoins(c) {
		h.pending.Go(func() { h.approve(j) })
	}
}

func (h *Handler) dispatch(work []taken) {
	for _, t := range work {
		h.pending.Go(func() { h.hand(t) })
	}
}

func (h *Handler) signed(body []byte, header string) bool {
	hexSum, ok := strings.CutPrefix(header, signaturePrefix)
	if !ok || h.d.AppSecret == "" {
		return false
	}
	got, err := hex.DecodeString(hexSum)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(h.d.AppSecret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// ownerMessages are the messages of the owner in a served group of this business number; every other one is skipped.
func (h *Handler) ownerMessages(c call) []message {
	var out []message
	for _, e := range c.Entry {
		if e.ID != h.d.BusinessAccountID {
			continue
		}
		for _, ch := range e.Changes {
			if ch.Field != messagesField || ch.Value.Metadata.PhoneNumberID != h.d.PhoneNumberID {
				log.Debug().Msgf("skipped a WhatsApp %s change", ch.Field)
				continue
			}
			for _, m := range ch.Value.Messages {
				if m.ID == "" || m.FromUserID != h.d.OwnerUserID || !slices.Contains(h.d.GroupIDs, m.GroupID) {
					continue
				}
				out = append(out, m)
			}
		}
	}
	return out
}

// ownerJoins are the join requests of the owner in a served group of this business number. Any other request stays
// pending: only the owner may read the group's run events.
func (h *Handler) ownerJoins(c call) []groupEvent {
	var out []groupEvent
	for _, e := range c.Entry {
		if e.ID != h.d.BusinessAccountID {
			continue
		}
		for _, ch := range e.Changes {
			if ch.Field != participantsField || ch.Value.Metadata.PhoneNumberID != h.d.PhoneNumberID {
				continue
			}
			for _, g := range ch.Value.Groups {
				if g.Type != joinRequestType || g.JoinRequestID == "" || !slices.Contains(h.d.GroupIDs, g.GroupID) {
					continue
				}
				if g.UserID == "" || g.UserID != h.d.OwnerUserID {
					log.Warn().Msgf("left join request %s of WhatsApp group %s pending: it is not the owner's", g.JoinRequestID, g.GroupID)
					continue
				}
				out = append(out, g)
			}
		}
	}
	return out
}

func (h *Handler) approve(g groupEvent) {
	ctx, cancel := context.WithTimeout(h.background, workTimeout)
	defer cancel()
	if h.d.Joins == nil {
		log.Ctx(ctx).Warn().Msgf("cannot approve the owner's join request %s of WhatsApp group %s: no approver is set", g.JoinRequestID, g.GroupID)
		return
	}
	if err := h.d.Joins.ApproveJoinRequest(ctx, g.GroupID, g.JoinRequestID); err != nil {
		log.Ctx(ctx).Error().Err(err).Msgf("cannot approve the owner's join request %s of WhatsApp group %s", g.JoinRequestID, g.GroupID)
		return
	}
	log.Ctx(ctx).Info().Msgf("approved the owner's join request %s of WhatsApp group %s", g.JoinRequestID, g.GroupID)
}

// take stores a message and keeps it for a restart, before the reply to Meta; fresh is false for a known message.
func (h *Handler) take(ctx context.Context, m message) (taken, bool, error) {
	channelID := domain.WhatsAppChannel(m.GroupID)
	stored := domain.ChannelMessage{ChannelID: channelID, TS: m.ID, UserID: m.FromUserID, TakenAt: h.d.Now()}
	t := taken{msg: controllerslack.Message{ChannelID: string(channelID), UserID: m.FromUserID, TS: m.ID}}
	switch m.Type {
	case "text":
		stored.Text, t.msg.Text = m.Text.Body, m.Text.Body
	case "audio":
		stored.Files = []domain.ChannelFile{{Name: voiceName, Mimetype: m.Audio.MimeType, URL: m.Audio.ID}}
		t.msg.Files = []controllerslack.File{{Name: voiceName, Mimetype: m.Audio.MimeType, URL: m.Audio.ID}}
	default:
		t.unsupported = true
	}
	if keeping, ok := h.d.Messages.(IKeepingStore); ok && !t.unsupported {
		fresh, err := keeping.SaveAndKeep(ctx, stored)
		return t, fresh, err
	}
	fresh, err := h.d.Messages.Save(ctx, stored)
	if err != nil || !fresh || t.unsupported {
		return t, fresh, err
	}
	if _, err := h.d.Taken.Keep(ctx, domain.TakenMessage{ChannelID: string(channelID), TS: m.ID}, h.d.Now()); err != nil {
		return t, false, err
	}
	return t, true, nil
}

func (h *Handler) hand(t taken) {
	ctx, cancel := context.WithTimeout(h.background, workTimeout)
	defer cancel()
	if t.unsupported {
		if err := h.d.Notices.Thread(ctx, t.msg.ChannelID, t.msg.TS, unsupportedText); err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot tell %s that message %s is not supported", t.msg.ChannelID, t.msg.TS)
		}
		return
	}
	if err := h.d.Intake.NewRequest(ctx, t.msg); err != nil {
		log.Ctx(ctx).Error().Err(err).Msgf("cannot handle WhatsApp message %s in %s", t.msg.TS, t.msg.ChannelID)
	}
}
