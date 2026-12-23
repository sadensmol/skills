package controllerwhatsapp_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	controllerwhatsapp "github.com/sadensmol/autopilot/internal/controller/whatsapp"
	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	appSecret   = "app-secret-qa"   // pragma: allowlist secret
	verifyToken = "verify-token-qa" // pragma: allowlist secret
	phoneID     = "PHONE1"
	accountID   = "WABA1"
	ownerUser   = "US.13491208655302741918"
	group       = "G1"
	groupChan   = "whatsapp:G1"
)

var handlerNow = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

type memoryMessages struct {
	mu    sync.Mutex
	saved []domain.ChannelMessage
	fail  error
}

func (m *memoryMessages) Save(_ context.Context, msg domain.ChannelMessage) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return false, m.fail
	}
	for _, s := range m.saved {
		if s.ChannelID == msg.ChannelID && s.TS == msg.TS {
			return false, nil
		}
	}
	m.saved = append(m.saved, msg)
	return true, nil
}

func (m *memoryMessages) Saved() []domain.ChannelMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]domain.ChannelMessage(nil), m.saved...)
}

type keptMessages struct {
	mu   sync.Mutex
	kept []domain.TakenMessage
}

func (k *keptMessages) Keep(_ context.Context, m domain.TakenMessage, _ time.Time) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.kept = append(k.kept, m)
	return true, nil
}

func (k *keptMessages) Kept() []domain.TakenMessage {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]domain.TakenMessage(nil), k.kept...)
}

type takenRequests struct {
	mu   sync.Mutex
	took []controllerslack.Message
}

func (t *takenRequests) NewRequest(_ context.Context, m controllerslack.Message) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.took = append(t.took, m)
	return nil
}

func (t *takenRequests) Took() []controllerslack.Message {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]controllerslack.Message(nil), t.took...)
}

type notice struct {
	ChannelID, ThreadTS, Text string
}

type toldNotices struct {
	mu   sync.Mutex
	told []notice
}

func (n *toldNotices) Thread(_ context.Context, channelID, threadTS, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.told = append(n.told, notice{ChannelID: channelID, ThreadTS: threadTS, Text: text})
	return nil
}

func (n *toldNotices) Told() []notice {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]notice(nil), n.told...)
}

type webhook struct {
	handler  *controllerwhatsapp.Handler
	messages *memoryMessages
	kept     *keptMessages
	intake   *takenRequests
	notices  *toldNotices
}

func newWebhook() *webhook {
	w := &webhook{messages: &memoryMessages{}, kept: &keptMessages{}, intake: &takenRequests{}, notices: &toldNotices{}}
	w.handler = controllerwhatsapp.NewHandler(context.Background(), controllerwhatsapp.HandlerData{
		AppSecret:         appSecret,
		VerifyToken:       verifyToken,
		PhoneNumberID:     phoneID,
		BusinessAccountID: accountID,
		OwnerUserID:       ownerUser,
		GroupIDs:          []string{group},
		Messages:          w.messages,
		Taken:             w.kept,
		Intake:            w.intake,
		Notices:           w.notices,
		Now:               func() time.Time { return handlerNow },
	})
	return w
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return fmt.Sprintf("sha256=%s", hex.EncodeToString(mac.Sum(nil)))
}

func (w *webhook) post(body []byte, signature string) int {
	req := httptest.NewRequest(http.MethodPost, controllerwhatsapp.Path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if signature != "" {
		req.Header.Set("X-Hub-Signature-256", signature)
	}
	rec := httptest.NewRecorder()
	w.handler.ServeHTTP(rec, req)
	w.handler.Wait()
	return rec.Code
}

// change is one change of an entry; entry is the business account id the call names.
type change struct {
	entry, field, phone string
	messages            []map[string]any
}

func body(t *testing.T, changes ...change) []byte {
	t.Helper()
	entries := make([]any, 0, len(changes))
	for _, c := range changes {
		entries = append(entries, map[string]any{"id": c.entry, "changes": []any{map[string]any{"field": c.field, "value": map[string]any{
			"messaging_product": "whatsapp", "metadata": map[string]any{"phone_number_id": c.phone}, "messages": c.messages}}}})
	}
	raw, err := json.Marshal(map[string]any{"object": "whatsapp_business_account", "entry": entries})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func ownChange(messages ...map[string]any) change {
	return change{entry: accountID, field: "messages", phone: phoneID, messages: messages}
}

func text(groupID, from, id, words string) map[string]any {
	return map[string]any{"group_id": groupID, "from_user_id": from, "id": id, "timestamp": "1797724920", "type": "text",
		"text": map[string]any{"body": words}}
}

func TestHandler_SubscriptionWithTheVerifyToken_EchoesTheChallenge(t *testing.T) {
	w := newWebhook()
	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("%s?hub.mode=subscribe&hub.verify_token=%s&hub.challenge=1158201444", controllerwhatsapp.Path, verifyToken), nil)
	rec := httptest.NewRecorder()

	w.handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "1158201444" {
		t.Fatalf("status %d, body %q; want 200 and the challenge", rec.Code, rec.Body.String())
	}
}

func TestHandler_SubscriptionWithoutTheVerifyToken_IsForbidden(t *testing.T) {
	tests := map[string]string{
		"wrong token":   "hub.mode=subscribe&hub.verify_token=guess&hub.challenge=1",
		"no token":      "hub.mode=subscribe&hub.challenge=1",
		"token prefix":  fmt.Sprintf("hub.mode=subscribe&hub.verify_token=%s&hub.challenge=1", verifyToken[:5]),
		"wrong mode":    fmt.Sprintf("hub.mode=unsubscribe&hub.verify_token=%s&hub.challenge=1", verifyToken),
		"no parameters": "",
	}
	for name, query := range tests {
		t.Run(name, func(t *testing.T) {
			w := newWebhook()
			rec := httptest.NewRecorder()

			w.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("%s?%s", controllerwhatsapp.Path, query), nil))

			if rec.Code != http.StatusForbidden || rec.Body.String() == "1" {
				t.Fatalf("status %d, body %q; want 403 without the challenge", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestHandler_OwnerText_IsStoredKeptAndHandedOver(t *testing.T) {
	w := newWebhook()
	raw := body(t, ownChange(text(group, ownerUser, "wamid.T1", "status")))

	code := w.post(raw, sign(appSecret, raw))

	if code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	saved := w.messages.Saved()
	if len(saved) != 1 || saved[0].ChannelID != groupChan || saved[0].TS != "wamid.T1" || saved[0].UserID != ownerUser ||
		saved[0].Text != "status" || !saved[0].TakenAt.Equal(handlerNow) {
		t.Fatalf("saved = %+v", saved)
	}
	if kept := w.kept.Kept(); len(kept) != 1 || kept[0] != (domain.TakenMessage{ChannelID: groupChan, TS: "wamid.T1"}) {
		t.Fatalf("kept = %+v; the message must be safe from a restart before the reply", kept)
	}
	took := w.intake.Took()
	if len(took) != 1 || took[0].ChannelID != groupChan || took[0].TS != "wamid.T1" || took[0].Text != "status" || took[0].ThreadTS != "" {
		t.Fatalf("handed over = %+v", took)
	}
}

func TestHandler_OwnerVoice_IsHandedOverAsAVoiceFile(t *testing.T) {
	w := newWebhook()
	voice := map[string]any{"group_id": group, "from_user_id": ownerUser, "id": "wamid.V1", "timestamp": "1797724920", "type": "audio",
		"audio": map[string]any{"id": "1013859600285441", "mime_type": "audio/ogg; codecs=opus", "voice": true}}
	raw := body(t, ownChange(voice))

	code := w.post(raw, sign(appSecret, raw))

	if code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	want := []controllerslack.File{{Name: "voice.ogg", Mimetype: "audio/ogg; codecs=opus", URL: "1013859600285441"}}
	took := w.intake.Took()
	if len(took) != 1 || took[0].Text != "" || len(took[0].Files) != 1 || took[0].Files[0] != want[0] {
		t.Fatalf("handed over = %+v, want one voice file %+v", took, want)
	}
	saved := w.messages.Saved()
	if len(saved) != 1 || len(saved[0].Files) != 1 || saved[0].Files[0] != (domain.ChannelFile{Name: "voice.ogg", Mimetype: "audio/ogg; codecs=opus", URL: "1013859600285441"}) {
		t.Fatalf("saved = %+v", saved)
	}
}

func TestHandler_KnownMessage_IsNotHandedOverAgain(t *testing.T) {
	w := newWebhook()
	raw := body(t, ownChange(text(group, ownerUser, "wamid.T2", "add a dark theme")))

	first := w.post(raw, sign(appSecret, raw))
	again := w.post(raw, sign(appSecret, raw))

	if first != http.StatusOK || again != http.StatusOK {
		t.Fatalf("status %d then %d, want 200 both times", first, again)
	}
	if took := w.intake.Took(); len(took) != 1 {
		t.Fatalf("handed over %d times, want once: %+v", len(took), took)
	}
}

func TestHandler_StoreFailure_AsksMetaToRetry(t *testing.T) {
	w := newWebhook()
	w.messages.fail = errors.New("disk full")
	raw := body(t, ownChange(text(group, ownerUser, "wamid.T3", "add a dark theme")))

	code := w.post(raw, sign(appSecret, raw))

	if code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 so Meta sends it again", code)
	}
	if took := w.intake.Took(); len(took) != 0 {
		t.Fatalf("a message that is not stored was handed over: %+v", took)
	}
}

func TestHandler_SignatureThatIsNotTheExactHMAC_IsForbiddenAndTakesNothing(t *testing.T) {
	raw := body(t, ownChange(text(group, ownerUser, "wamid.S1", "status")))
	good := sign(appSecret, raw)
	tests := map[string]string{
		"no header":        "",
		"other secret":     sign("another-secret", raw),
		"other body":       sign(appSecret, append(append([]byte(nil), raw...), ' ')),
		"no sha256 prefix": strings.TrimPrefix(good, "sha256="),
		"sha1 prefix":      fmt.Sprintf("sha1=%s", strings.TrimPrefix(good, "sha256=")),
		"truncated":        good[:len(good)-2],
		"not hex":          fmt.Sprintf("sha256=%s", strings.Repeat("z", 64)),
	}
	for name, signature := range tests {
		t.Run(name, func(t *testing.T) {
			w := newWebhook()

			code := w.post(raw, signature)

			if code != http.StatusForbidden {
				t.Fatalf("status %d, want 403", code)
			}
			if len(w.messages.Saved()) != 0 || len(w.kept.Kept()) != 0 || len(w.intake.Took()) != 0 {
				t.Fatalf("an unsigned call took a message: saved %+v, kept %+v, handed %+v", w.messages.Saved(), w.kept.Kept(), w.intake.Took())
			}
		})
	}
}

func TestHandler_MessagesFromOtherSources_AreSkippedNextToTheOwnersMessage(t *testing.T) {
	tests := map[string]change{
		"other business account": {entry: "WABA-OTHER", field: "messages", phone: phoneID, messages: []map[string]any{text(group, ownerUser, "wamid.X", "go")}},
		"other phone number":     {entry: accountID, field: "messages", phone: "PHONE-OTHER", messages: []map[string]any{text(group, ownerUser, "wamid.X", "go")}},
		"group not configured":   ownChange(text("G-OTHER", ownerUser, "wamid.X", "go")),
		"other sender":           ownChange(text(group, "US.999", "wamid.X", "go")),
		"other field":            {entry: accountID, field: "group_lifecycle_update", phone: phoneID, messages: []map[string]any{text(group, ownerUser, "wamid.X", "go")}},
	}
	for name, other := range tests {
		t.Run(name, func(t *testing.T) {
			w := newWebhook()
			raw := body(t, other, ownChange(text(group, ownerUser, "wamid.OK", "status")))

			code := w.post(raw, sign(appSecret, raw))

			if code != http.StatusOK {
				t.Fatalf("status %d, want 200", code)
			}
			took := w.intake.Took()
			if len(took) != 1 || took[0].TS != "wamid.OK" {
				t.Fatalf("handed over %+v, want only the owner's message wamid.OK", took)
			}
			if saved := w.messages.Saved(); len(saved) != 1 || saved[0].TS != "wamid.OK" {
				t.Fatalf("saved %+v, want only wamid.OK", saved)
			}
			if len(w.notices.Told()) != 0 {
				t.Fatalf("a skipped message got a line: %+v", w.notices.Told())
			}
		})
	}
}

func TestHandler_MalformedBody_IsABadRequest(t *testing.T) {
	w := newWebhook()
	raw := []byte(`{"object": "whatsapp_business_account", "entry": [`)

	code := w.post(raw, sign(appSecret, raw))

	if code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", code)
	}
}

func TestHandler_BodyAbove3MB_IsRefused(t *testing.T) {
	w := newWebhook()
	raw := body(t, ownChange(text(group, ownerUser, "wamid.BIG", strings.Repeat("a", 3<<20))))

	code := w.post(raw, sign(appSecret, raw))

	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", code)
	}
	if len(w.intake.Took()) != 0 {
		t.Fatal("an oversized call was handed over")
	}
}

func TestHandler_UnsupportedMessageType_GetsOneLineAndNoRequest(t *testing.T) {
	w := newWebhook()
	image := map[string]any{"group_id": group, "from_user_id": ownerUser, "id": "wamid.I1", "timestamp": "1797724920", "type": "image",
		"image": map[string]any{"id": "2754859441498128", "mime_type": "image/jpeg"}}
	raw := body(t, ownChange(image))

	code := w.post(raw, sign(appSecret, raw))

	if code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	if took := w.intake.Took(); len(took) != 0 {
		t.Fatalf("an image became a request: %+v", took)
	}
	told := w.notices.Told()
	if len(told) != 1 || told[0].ChannelID != groupChan || told[0].Text != "Only text and voice messages work here." {
		t.Fatalf("told %+v, want one line in %s", told, groupChan)
	}
}
