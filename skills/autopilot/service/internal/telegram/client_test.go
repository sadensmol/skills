package telegram_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/telegram"
	"github.com/sadensmol/autopilot/tests"
)

const (
	botToken            = "qa-telegram-bot-token-77" // pragma: allowlist secret
	groupChat           = domain.TelegramChat(-1001234567890)
	maxMessageUTF16     = 4096
	requestMessageID    = 42
	allowedSender       = 123456789
	chatNotFound        = "Bad Request: chat not found"
	proxyErrorPage      = "<html><body>502 Bad Gateway</body></html>"
	updatesWait         = time.Second
	longTextLineLength  = 100
	longTextLines       = 60
	emojiCount          = 3000
	plainLongTextLength = 9000
)

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// captureLogs sends the global logger and the context logger to one buffer for the test.
func captureLogs(t *testing.T) (context.Context, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	logger := zerolog.New(&buf).Level(zerolog.TraceLevel)
	previous := log.Logger
	log.Logger = logger
	t.Cleanup(func() { log.Logger = previous })
	return logger.WithContext(context.Background()), &buf
}

func TestClient_Send_ShortText_IsOnePlainReplyToTheRequest(t *testing.T) {
	fake := tests.NewFakeTelegram(t, botToken)
	client := telegram.NewClient(fake.URL(), botToken, nil)

	err := client.Send(context.Background(), groupChat, requestMessageID, "Created ACM-12 <b>now</b> & *soon*")

	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	sent := fake.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent %d messages, want 1: %+v", len(sent), sent)
	}
	got := sent[0]
	if got.ChatID != int64(groupChat) || got.ReplyTo != requestMessageID || got.Text != "Created ACM-12 <b>now</b> & *soon*" {
		t.Fatalf("sent %+v, want the text as it is, to chat %d, as a reply to %d", got, groupChat, requestMessageID)
	}
	if got.ParseMode != "" {
		t.Fatalf("parse_mode = %q, want none: the answer is plain text", got.ParseMode)
	}
	if !got.AllowWithoutReply {
		t.Fatal("allow_sending_without_reply is not set: a deleted request would lose its answer")
	}
}

func TestClient_Send_LongText_ArrivesAsSeveralMessagesInOrder(t *testing.T) {
	var lines []string
	for n := range longTextLines {
		lines = append(lines, strings.Repeat(string(rune('a'+n%26)), longTextLineLength))
	}
	cases := map[string]struct {
		text string
		// atLineBreak is true when a line break is near the limit, so a part must end at one.
		atLineBreak bool
	}{
		"no_line_break":          {text: strings.Repeat("x", plainLongTextLength)},
		"emoji_count_as_two":     {text: strings.Repeat("😀", emojiCount)},
		"line_breaks_near_limit": {text: strings.Join(lines, "\n"), atLineBreak: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := tests.NewFakeTelegram(t, botToken)
			client := telegram.NewClient(fake.URL(), botToken, nil)

			err := client.Send(context.Background(), groupChat, requestMessageID, tc.text)

			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			sent := fake.Sent()
			if len(sent) < 2 {
				t.Fatalf("sent %d messages for %d UTF-16 units, want several", len(sent), utf16Len(tc.text))
			}
			var joined strings.Builder
			for n, part := range sent {
				if part.ChatID != int64(groupChat) {
					t.Fatalf("part %d went to chat %d, want %d", n, part.ChatID, groupChat)
				}
				if l := utf16Len(part.Text); l > maxMessageUTF16 || l == 0 {
					t.Fatalf("part %d has %d UTF-16 units, want 1 to %d", n, l, maxMessageUTF16)
				}
				if !utf8.ValidString(part.Text) {
					t.Fatalf("part %d is cut inside a character", n)
				}
				joined.WriteString(part.Text)
			}
			if !tc.atLineBreak {
				if joined.String() != tc.text {
					t.Fatal("the parts joined in order differ from the text")
				}
				return
			}
			if strings.ReplaceAll(joined.String(), "\n", "") != strings.ReplaceAll(tc.text, "\n", "") {
				t.Fatal("the parts joined in order differ from the text")
			}
			first := strings.TrimRight(sent[0].Text, "\n")
			if !strings.HasPrefix(tc.text, first) || !strings.HasPrefix(tc.text[len(first):], "\n") {
				t.Fatalf("the first part of %d UTF-16 units does not end at a line break", utf16Len(first))
			}
		})
	}
}

func TestClient_Send_PartFails_StopsBeforeTheNextPart(t *testing.T) {
	fake := tests.NewFakeTelegram(t, botToken)
	fake.FailSend(2, tests.TelegramFailure{Status: 400, Description: chatNotFound})
	client := telegram.NewClient(fake.URL(), botToken, nil)

	err := client.Send(context.Background(), groupChat, requestMessageID, strings.Repeat("y", 3*maxMessageUTF16))

	if err == nil {
		t.Fatal("Send returned no error, but the second part failed")
	}
	if calls := len(fake.CallsOf("sendMessage")); calls != 2 {
		t.Fatalf("sendMessage was called %d times, want 2: a part after a failed one arrives out of order", calls)
	}
}

func TestClient_Updates_ReadsTheMessagesFromTheOffset(t *testing.T) {
	fake := tests.NewFakeTelegram(t, botToken)
	fake.AddUpdate(tests.TelegramUpdate(9000, 40, int64(groupChat), allowedSender, "an old message", ""))
	fake.AddUpdate(tests.TelegramUpdate(9001, requestMessageID, int64(groupChat), allowedSender, "add a dark mode", "Which screen?"))
	client := telegram.NewClient(fake.URL(), botToken, nil)

	updates, err := client.Updates(context.Background(), 9001, updatesWait)

	if err != nil {
		t.Fatalf("Updates: %v", err)
	}
	if len(updates) != 1 {
		t.Fatalf("updates = %+v, want the one from offset 9001", updates)
	}
	u := updates[0]
	if u.UpdateID != 9001 || u.Message == nil {
		t.Fatalf("update = %+v", u)
	}
	m := u.Message
	if m.MessageID != requestMessageID || m.Text != "add a dark mode" || m.Chat.ID != int64(groupChat) {
		t.Fatalf("message = %+v", m)
	}
	if m.From == nil || m.From.ID != allowedSender || m.From.IsBot {
		t.Fatalf("from = %+v", m.From)
	}
	if m.ReplyToMessage == nil || m.ReplyToMessage.Text != "Which screen?" {
		t.Fatalf("reply_to_message = %+v, want the replied-to text", m.ReplyToMessage)
	}
	calls := fake.CallsOf("getUpdates")
	if len(calls) != 1 {
		t.Fatalf("getUpdates calls = %d", len(calls))
	}
	params := calls[0].Params
	if offset, _ := params["offset"].(float64); offset != 9001 && params["offset"] != "9001" {
		t.Fatalf("offset = %#v, want 9001", params["offset"])
	}
	if timeout, _ := params["timeout"].(float64); timeout != 1 && params["timeout"] != "1" {
		t.Fatalf("timeout = %#v, want the wait in seconds: 1", params["timeout"])
	}
	allowed := params["allowed_updates"]
	if list, ok := allowed.([]any); ok {
		if len(list) != 1 || list[0] != "message" {
			t.Fatalf("allowed_updates = %#v, want [message]", allowed)
		}
	} else if allowed != `["message"]` {
		t.Fatalf("allowed_updates = %#v, want [message]", allowed)
	}
}

func TestClient_FailedCall_NamesTheCauseButNeverTheToken(t *testing.T) {
	cases := map[string]struct {
		endpoint func(fake *tests.FakeTelegram) string
		failure  *tests.TelegramFailure
		// wantText is a word of the cause the error must keep; empty when only the token check applies.
		wantText string
	}{
		"telegram_refuses": {
			failure:  &tests.TelegramFailure{Status: 400, Description: chatNotFound},
			wantText: "chat not found",
		},
		"proxy_error_page": {
			failure: &tests.TelegramFailure{Status: 502, Raw: proxyErrorPage},
		},
		"too_many_requests": {
			failure:  &tests.TelegramFailure{Status: 429, Description: "Too Many Requests: retry after 3", RetryAfter: 3},
			wantText: "Too Many Requests",
		},
		"unreachable": {
			endpoint: func(fake *tests.FakeTelegram) string {
				url := fake.URL()
				fake.Server.Close()
				return url
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, logs := captureLogs(t)
			fake := tests.NewFakeTelegram(t, botToken)
			endpoint := fake.URL()
			if tc.endpoint != nil {
				endpoint = tc.endpoint(fake)
			}
			if tc.failure != nil {
				fake.FailUpdates(*tc.failure)
				fake.FailSend(1, *tc.failure)
			}
			client := telegram.NewClient(endpoint, botToken, nil)

			_, updatesErr := client.Updates(ctx, 0, updatesWait)
			sendErr := client.Send(ctx, groupChat, requestMessageID, "hello")

			for method, err := range map[string]error{"getUpdates": updatesErr, "sendMessage": sendErr} {
				if err == nil {
					t.Fatalf("%s returned no error", method)
				}
				if strings.Contains(err.Error(), botToken) {
					t.Fatalf("%s error shows the bot token: %v", method, err)
				}
				if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
					t.Fatalf("%s error = %v, want it to keep %q", method, err, tc.wantText)
				}
			}
			if strings.Contains(logs.String(), botToken) {
				t.Fatal("a log line shows the bot token")
			}
		})
	}
}

func TestClient_WrongToken_IsRefusedWithoutShowingIt(t *testing.T) {
	const wrongToken = "qa-wrong-telegram-token-13" // pragma: allowlist secret
	fake := tests.NewFakeTelegram(t, botToken)
	client := telegram.NewClient(fake.URL(), wrongToken, nil)

	_, err := client.Updates(context.Background(), 0, updatesWait)

	if err == nil || !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatalf("error = %v, want Telegram's Unauthorized", err)
	}
	if strings.Contains(err.Error(), wrongToken) {
		t.Fatalf("error shows the token: %v", err)
	}
}
