package telegram_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	voiceFileID         = "AwACAgIAAxkBAAIB"
	voiceFilePath       = "voice/file_7.oga"
	voiceRefused        = "Bad Request: VOICE_MESSAGES_FORBIDDEN"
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

func TestClient_Download_ReadsTheFileThroughGetFileAndTheFileLinkOfTheBot(t *testing.T) {
	clip := []byte("OggS a voice note of the owner")
	fake := tests.NewFakeTelegram(t, botToken)
	fake.AddFile(voiceFileID, voiceFilePath, clip)
	client := telegram.NewClient(fake.URL(), botToken, nil)

	got, err := client.Download(context.Background(), voiceFileID)

	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if !bytes.Equal(got, clip) {
		t.Fatalf("Download = %q, want the bytes of the file %q", got, clip)
	}
	calls := fake.CallsOf("getFile")
	if len(calls) != 1 || calls[0].Params["file_id"] != voiceFileID {
		t.Fatalf("getFile calls = %+v, want one for file %s", calls, voiceFileID)
	}
	if links := fake.Downloads(); len(links) != 1 || links[0] != voiceFilePath {
		t.Fatalf("file links read = %v, want only %s", links, voiceFilePath)
	}
}

func TestClient_Download_FileSize_AllowsUpToTwentyMegabytesAndRefusesMore(t *testing.T) {
	cases := map[string]struct {
		size    int
		refused bool
	}{
		"large_but_allowed": {size: 19 * 1000 * 1000},
		"over_the_limit":    {size: 21 * 1024 * 1024, refused: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := tests.NewFakeTelegram(t, botToken)
			fake.AddFile(voiceFileID, voiceFilePath, bytes.Repeat([]byte{'v'}, tc.size))
			client := telegram.NewClient(fake.URL(), botToken, nil)

			got, err := client.Download(context.Background(), voiceFileID)

			if tc.refused {
				if err == nil || len(got) != 0 {
					t.Fatalf("Download of %d bytes = %d bytes, error %v; want a refusal: Telegram serves files up to 20 MB", tc.size, len(got), err)
				}
				if strings.Contains(err.Error(), botToken) {
					t.Fatalf("error shows the bot token: %v", err)
				}
				return
			}
			if err != nil || len(got) != tc.size {
				t.Fatalf("Download of %d bytes = %d bytes, error %v; want the whole file", tc.size, len(got), err)
			}
		})
	}
}

func TestClient_SendVoice_IsOneVoiceNoteReplyingToTheRequest(t *testing.T) {
	ogg := []byte("OggS the spoken answer")
	fake := tests.NewFakeTelegram(t, botToken)
	client := telegram.NewClient(fake.URL(), botToken, nil)

	err := client.SendVoice(context.Background(), groupChat, requestMessageID, ogg)

	if err != nil {
		t.Fatalf("SendVoice: %v", err)
	}
	voices := fake.Voices()
	if len(voices) != 1 {
		t.Fatalf("sent %d voice notes, want 1: %+v", len(voices), voices)
	}
	got := voices[0]
	if got.ChatID != int64(groupChat) || got.ReplyTo != requestMessageID || !bytes.Equal(got.Content, ogg) {
		t.Fatalf("voice note = %+v, want %q to chat %d as a reply to %d", got, ogg, groupChat, requestMessageID)
	}
	if !got.AllowWithoutReply {
		t.Fatal("allow_sending_without_reply is not set: a deleted request would lose its voice answer")
	}
	if len(fake.Sent()) != 0 {
		t.Fatalf("text messages = %+v, want none", fake.Sent())
	}
}

func TestClient_VoiceCall_Fails_NamesTheCauseButNeverTheToken(t *testing.T) {
	download := func(ctx context.Context, c *telegram.Client) error {
		_, err := c.Download(ctx, voiceFileID)
		return err
	}
	sendVoice := func(ctx context.Context, c *telegram.Client) error {
		return c.SendVoice(ctx, groupChat, requestMessageID, []byte("OggS the spoken answer"))
	}
	cases := map[string]struct {
		call    func(ctx context.Context, c *telegram.Client) error
		prepare func(fake *tests.FakeTelegram) string
		// wantText is a word of the cause the error must keep; empty when only the token check applies.
		wantText string
	}{
		"getFile_refuses_the_file": {
			call:     download,
			prepare:  func(fake *tests.FakeTelegram) string { return fake.URL() },
			wantText: "invalid file_id",
		},
		"file_link_not_found": {
			call: download,
			prepare: func(fake *tests.FakeTelegram) string {
				fake.AddFile(voiceFileID, voiceFilePath, []byte("OggS"))
				fake.FailFileLink(tests.TelegramFailure{Status: 404, Raw: proxyErrorPage})
				return fake.URL()
			},
		},
		"file_link_connection_dropped": {
			call: download,
			prepare: func(fake *tests.FakeTelegram) string {
				fake.AddFile(voiceFileID, voiceFilePath, []byte("OggS"))
				dropped := tests.TelegramFailure{Hangup: true}
				fake.FailFileLink(dropped, dropped, dropped)
				return fake.URL()
			},
		},
		"download_unreachable": {
			call: download,
			prepare: func(fake *tests.FakeTelegram) string {
				url := fake.URL()
				fake.Server.Close()
				return url
			},
		},
		"sendVoice_refused": {
			call: sendVoice,
			prepare: func(fake *tests.FakeTelegram) string {
				fake.FailVoice(tests.TelegramFailure{Status: 400, Description: voiceRefused})
				return fake.URL()
			},
			wantText: "VOICE_MESSAGES_FORBIDDEN",
		},
		"sendVoice_connection_dropped": {
			call: sendVoice,
			prepare: func(fake *tests.FakeTelegram) string {
				fake.FailVoice(tests.TelegramFailure{Hangup: true})
				return fake.URL()
			},
		},
		"sendVoice_unreachable": {
			call: sendVoice,
			prepare: func(fake *tests.FakeTelegram) string {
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
			client := telegram.NewClient(tc.prepare(fake), botToken, nil)

			err := tc.call(ctx, client)

			if err == nil {
				t.Fatal("the call returned no error")
			}
			if strings.Contains(err.Error(), botToken) {
				t.Fatalf("error shows the bot token: %v", err)
			}
			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error = %v, want it to keep %q", err, tc.wantText)
			}
			if strings.Contains(logs.String(), botToken) {
				t.Fatal("a log line shows the bot token")
			}
		})
	}
}

func TestClient_Download_GetFileWithoutTheSizeOrThePath_IsRefusedWithoutTheToken(t *testing.T) {
	cases := map[string]struct {
		// result is the getFile result; the file link serves link bytes.
		result map[string]any
		link   int
	}{
		"no_file_size_and_over_the_limit": {result: map[string]any{"file_id": voiceFileID, "file_path": voiceFilePath}, link: 21 * 1024 * 1024},
		"no_file_path":                    {result: map[string]any{"file_id": voiceFileID, "file_size": 4}, link: 4},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case fmt.Sprintf("/bot%s/getFile", botToken):
					if err := json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": tc.result}); err != nil {
						t.Error(err)
					}
				case fmt.Sprintf("/file/bot%s/%s", botToken, voiceFilePath):
					if _, err := w.Write(bytes.Repeat([]byte{'v'}, tc.link)); err != nil {
						t.Error(err)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			client := telegram.NewClient(server.URL, botToken, nil)

			got, err := client.Download(context.Background(), voiceFileID)

			if err == nil || len(got) != 0 {
				t.Fatalf("Download = %d bytes, error %v; want a refusal", len(got), err)
			}
			if strings.Contains(err.Error(), botToken) {
				t.Fatalf("error shows the bot token: %v", err)
			}
		})
	}
}
