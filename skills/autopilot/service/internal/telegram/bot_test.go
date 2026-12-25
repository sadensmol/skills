package telegram_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	controllertelegram "github.com/sadensmol/autopilot/internal/controller/telegram"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/telegram"
	"github.com/sadensmol/autopilot/tests"
)

const ownBotID = 777000111

// getMeServer answers getMe of botToken with the bot's own user, and any other token with Unauthorized.
func getMeServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != fmt.Sprintf("/bot%s/getMe", botToken) {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"is_bot":true,"first_name":"autopilot","username":"acme_autopilot_bot"}}`, ownBotID)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestClient_Me_ReadsTheBotsOwnUser(t *testing.T) {
	client := telegram.NewClient(getMeServer(t).URL, botToken, nil)

	me, err := client.Me(context.Background())

	if err != nil {
		t.Fatalf("Me: %v", err)
	}
	if me.ID != ownBotID || !me.IsBot {
		t.Fatalf("Me = %+v, want the bot %d", me, ownBotID)
	}
}

func TestClient_Me_Refused_NamesTheCauseButNeverTheToken(t *testing.T) {
	const wrongToken = "qa-wrong-telegram-token-31" // pragma: allowlist secret
	client := telegram.NewClient(getMeServer(t).URL, wrongToken, nil)

	_, err := client.Me(context.Background())

	var refused *telegram.APIError
	if !errors.As(err, &refused) || refused.Status != http.StatusUnauthorized {
		t.Fatalf("error = %v, want Telegram's 401 as an APIError", err)
	}
	if strings.Contains(err.Error(), wrongToken) {
		t.Fatalf("error shows the token: %v", err)
	}
}

func TestClient_TooManyRequests_CarriesTheRetryAfter(t *testing.T) {
	fake := tests.NewFakeTelegram(t, botToken)
	fake.FailUpdates(tests.TelegramFailure{Status: http.StatusTooManyRequests, Description: "Too Many Requests: retry after 3", RetryAfter: 3})
	client := telegram.NewClient(fake.URL(), botToken, nil)

	_, err := client.Updates(context.Background(), 0, updatesWait)

	var refused *telegram.APIError
	if !errors.As(err, &refused) || refused.RetryAfter != 3*time.Second {
		t.Fatalf("error = %#v, want an APIError with RetryAfter 3s", err)
	}
}

// throttledUpdates asks the first poll to wait retryAfter, then serves one message, then blocks until ctx ends.
type throttledUpdates struct {
	mu         sync.Mutex
	retryAfter time.Duration
	times      []time.Time
}

func (u *throttledUpdates) Updates(ctx context.Context, _ int64, _ time.Duration) ([]telegram.Update, error) {
	u.mu.Lock()
	u.times = append(u.times, time.Now())
	n := len(u.times)
	u.mu.Unlock()
	switch n {
	case 1:
		return nil, &telegram.APIError{Method: "getUpdates", Status: http.StatusTooManyRequests, RetryAfter: u.retryAfter}
	case 2:
		return []telegram.Update{{UpdateID: 9001, Message: &telegram.Message{
			MessageID: requestMessageID, From: &telegram.User{ID: allowedSender},
			Chat: telegram.Chat{ID: int64(groupChat), Type: "supergroup"}, Text: "add a dark mode",
		}}}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (u *throttledUpdates) Times() []time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]time.Time(nil), u.times...)
}

type keptMessages struct {
	mu   sync.Mutex
	kept []controllertelegram.Message
}

func (k *keptMessages) TelegramRequest(_ context.Context, m controllertelegram.Message) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.kept = append(k.kept, m)
	return nil
}

func (k *keptMessages) Count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.kept)
}

func TestListen_TooManyRequests_WaitsAsLongAsTelegramAsks(t *testing.T) {
	const retryAfter = 150 * time.Millisecond
	updates := &throttledUpdates{retryAfter: retryAfter}
	intake := &keptMessages{}
	h := controllertelegram.NewHandler(context.Background(), controllertelegram.HandlerData{
		AllowedUserIDs: []int64{allowedSender}, Chats: []domain.TelegramChat{groupChat}, Intake: intake,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- controllertelegram.Listen(ctx, updates, h, controllertelegram.Backoff{First: 5 * time.Millisecond, Max: 10 * time.Millisecond})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for intake.Count() == 0 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("the message after the 429 never reached the intake")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Listen returned %v at shutdown, want nil", err)
	}
	h.Wait()

	times := updates.Times()
	if gap := times[1].Sub(times[0]); gap < retryAfter {
		t.Fatalf("pause after a 429 = %s, want at least the %s Telegram asked for", gap, retryAfter)
	}
}

func TestClient_Send_EmptyText_IsRefusedBeforeAnyCall(t *testing.T) {
	fake := tests.NewFakeTelegram(t, botToken)
	client := telegram.NewClient(fake.URL(), botToken, nil)

	err := client.Send(context.Background(), groupChat, requestMessageID, "")

	if err == nil {
		t.Fatal("Send of an empty text returned no error: Telegram refuses it, and the caller would think it arrived")
	}
	if calls := fake.CallsOf("sendMessage"); len(calls) != 0 {
		t.Fatalf("sendMessage was called %d times for an empty text", len(calls))
	}
}

// rawServer answers every call with this status and body.
func rawServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestClient_ReplyThatIsNotTelegrams_IsAnErrorWithoutTheToken(t *testing.T) {
	cases := map[string]struct {
		endpoint func(t *testing.T) string
	}{
		"ok_status_with_a_page":    {endpoint: func(t *testing.T) string { return rawServer(t, http.StatusOK, proxyErrorPage).URL }},
		"result_of_the_wrong_kind": {endpoint: func(t *testing.T) string { return rawServer(t, http.StatusOK, `{"ok":true,"result":"not a list"}`).URL }},
		"endpoint_is_no_url":       {endpoint: func(*testing.T) string { return "http://[::1" }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client := telegram.NewClient(tc.endpoint(t), botToken, nil)

			updates, err := client.Updates(context.Background(), 0, updatesWait)

			if err == nil {
				t.Fatalf("Updates = %v with no error, want an error: a broken reply is not an empty one", updates)
			}
			if strings.Contains(err.Error(), botToken) {
				t.Fatalf("error shows the bot token: %v", err)
			}
		})
	}
}
