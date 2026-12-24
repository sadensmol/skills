package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TelegramCall is one Bot API call the fake received, with its parameters from the JSON body, the form or the query.
type TelegramCall struct {
	Method string
	Params map[string]any
}

// TelegramSent is one sendMessage call the fake accepted.
type TelegramSent struct {
	ChatID  int64
	Text    string
	ReplyTo int64
	// AllowWithoutReply is reply_parameters.allow_sending_without_reply.
	AllowWithoutReply bool
	// ParseMode is set when the call asked Telegram to read markup in the text.
	ParseMode string
}

// TelegramFailure is the answer the fake gives instead of a success: ok:false with a description, or a raw body.
type TelegramFailure struct {
	Status      int
	Description string
	RetryAfter  int
	// Raw, when set, is the body as it is, as a proxy error page is.
	Raw string
}

// FakeTelegram is an httptest Telegram Bot API of one bot: getUpdates and sendMessage under /bot<token>/.
type FakeTelegram struct {
	Server *httptest.Server
	token  string

	mu      sync.Mutex
	calls   []TelegramCall
	sent    []TelegramSent
	updates []map[string]any
	// failUpdates and failSends answer the next calls of each method with a failure, in order.
	failUpdates []TelegramFailure
	failSends   map[int]TelegramFailure
	sendCount   int
}

func NewFakeTelegram(t *testing.T, token string) *FakeTelegram {
	f := &FakeTelegram{token: token, failSends: map[int]TelegramFailure{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Server.Close)
	return f
}

// URL is the Bot API endpoint of the fake, the value in place of api.telegram.org.
func (f *FakeTelegram) URL() string {
	return f.Server.URL
}

// AddUpdate queues one update for getUpdates; its update_id must rise with each call.
func (f *FakeTelegram) AddUpdate(update map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, update)
}

// FailUpdates answers the next getUpdates calls with these failures, one each.
func (f *FakeTelegram) FailUpdates(failures ...TelegramFailure) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failUpdates = append(f.failUpdates, failures...)
}

// FailSend answers the n-th sendMessage call, counted from 1 over the life of the fake, with the failure.
func (f *FakeTelegram) FailSend(n int, failure TelegramFailure) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failSends[n] = failure
}

func (f *FakeTelegram) Calls() []TelegramCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]TelegramCall(nil), f.calls...)
}

func (f *FakeTelegram) Sent() []TelegramSent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]TelegramSent(nil), f.sent...)
}

// CallsOf are the calls of one method, in order.
func (f *FakeTelegram) CallsOf(method string) []TelegramCall {
	var out []TelegramCall
	for _, c := range f.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *FakeTelegram) serve(w http.ResponseWriter, r *http.Request) {
	prefix := fmt.Sprintf("/bot%s/", f.token)
	if !strings.HasPrefix(r.URL.Path, prefix) {
		writeTelegramFailure(w, TelegramFailure{Status: http.StatusUnauthorized, Description: "Unauthorized"})
		return
	}
	method := strings.TrimPrefix(r.URL.Path, prefix)
	params, err := telegramParams(r)
	if err != nil {
		writeTelegramFailure(w, TelegramFailure{Status: http.StatusBadRequest, Description: "Bad Request: " + err.Error()})
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, TelegramCall{Method: method, Params: params})
	f.mu.Unlock()
	switch method {
	case "getUpdates":
		f.getUpdates(w, params)
	case "sendMessage":
		f.sendMessage(w, params)
	default:
		writeTelegramFailure(w, TelegramFailure{Status: http.StatusNotFound, Description: "Not Found"})
	}
}

func (f *FakeTelegram) getUpdates(w http.ResponseWriter, params map[string]any) {
	f.mu.Lock()
	if len(f.failUpdates) > 0 {
		failure := f.failUpdates[0]
		f.failUpdates = f.failUpdates[1:]
		f.mu.Unlock()
		writeTelegramFailure(w, failure)
		return
	}
	offset, _ := telegramInt(params["offset"])
	var result []map[string]any
	for _, u := range f.updates {
		id, _ := telegramInt(u["update_id"])
		if id >= offset {
			result = append(result, u)
		}
	}
	f.mu.Unlock()
	if len(result) == 0 {
		time.Sleep(20 * time.Millisecond)
		result = []map[string]any{}
	}
	writeTelegramJSON(w, map[string]any{"ok": true, "result": result})
}

func (f *FakeTelegram) sendMessage(w http.ResponseWriter, params map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendCount++
	if failure, ok := f.failSends[f.sendCount]; ok {
		writeTelegramFailure(w, failure)
		return
	}
	chat, _ := telegramInt(params["chat_id"])
	text, _ := params["text"].(string)
	sent := TelegramSent{ChatID: chat, Text: text}
	if mode, ok := params["parse_mode"].(string); ok {
		sent.ParseMode = mode
	}
	if reply, ok := telegramObject(params["reply_parameters"]); ok {
		sent.ReplyTo, _ = telegramInt(reply["message_id"])
		sent.AllowWithoutReply, _ = reply["allow_sending_without_reply"].(bool)
	}
	f.sent = append(f.sent, sent)
	writeTelegramJSON(w, map[string]any{"ok": true, "result": map[string]any{
		"message_id": 1000 + len(f.sent), "chat": map[string]any{"id": chat}, "text": text,
	}})
}

// telegramParams reads the parameters as the Bot API does: a JSON body, a form body or the query.
func telegramParams(r *http.Request) (map[string]any, error) {
	params := map[string]any{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		if len(body) > 0 {
			if err := json.Unmarshal(body, &params); err != nil {
				return nil, err
			}
		}
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	for k, v := range r.Form {
		if _, ok := params[k]; !ok && len(v) > 0 {
			params[k] = v[0]
		}
	}
	return params, nil
}

func telegramInt(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	}
	return 0, false
}

func telegramObject(v any) (map[string]any, bool) {
	switch o := v.(type) {
	case map[string]any:
		return o, true
	case string:
		var out map[string]any
		return out, json.Unmarshal([]byte(o), &out) == nil
	}
	return nil, false
}

func writeTelegramFailure(w http.ResponseWriter, failure TelegramFailure) {
	if failure.Raw != "" {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(failure.Status)
		fmt.Fprint(w, failure.Raw)
		return
	}
	body := map[string]any{"ok": false, "error_code": failure.Status, "description": failure.Description}
	if failure.RetryAfter > 0 {
		body["parameters"] = map[string]any{"retry_after": failure.RetryAfter}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(failure.Status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		panic(err)
	}
}

func writeTelegramJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		panic(err)
	}
}

// TelegramUpdate is a getUpdates update with a text message; replyTo, when set, is the text of the message it replies to.
func TelegramUpdate(updateID, messageID, chatID, userID int64, text, replyTo string) map[string]any {
	message := map[string]any{
		"message_id": messageID,
		"from":       map[string]any{"id": userID, "is_bot": false},
		"chat":       map[string]any{"id": chatID, "type": "supergroup"},
		"text":       text,
	}
	if replyTo != "" {
		message["reply_to_message"] = map[string]any{"message_id": messageID - 1, "text": replyTo}
	}
	return map[string]any{"update_id": updateID, "message": message}
}
