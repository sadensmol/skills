package controllertelegram_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	controllertelegram "github.com/sadensmol/autopilot/internal/controller/telegram"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/telegram"
)

const (
	allowedUser  = int64(123456789)
	strangerUser = int64(555000111)
	widgetsChat  = domain.TelegramChat(-1001234567890)
	gizmosChat   = domain.TelegramChat(-1009876543210)
	unmappedChat = domain.TelegramChat(-1005550001111)
	pollTimeout  = 3 * time.Second
	voiceFile    = "AwACAgIAAxkBAAIB"
	nextFile     = "AwACAgIAAxkBAAIC"
)

// takenMessages stands in for the intake: it keeps every message the handler hands over.
type takenMessages struct {
	mu       sync.Mutex
	messages []controllertelegram.Message
}

func (t *takenMessages) TelegramRequest(_ context.Context, m controllertelegram.Message) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.messages = append(t.messages, m)
	return nil
}

func (t *takenMessages) Taken() []controllertelegram.Message {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]controllertelegram.Message(nil), t.messages...)
}

func newHandler(intake *takenMessages) *controllertelegram.Handler {
	return controllertelegram.NewHandler(context.Background(), controllertelegram.HandlerData{
		AllowedUserIDs: []int64{allowedUser},
		Chats:          []domain.TelegramChat{widgetsChat, gizmosChat},
		Intake:         intake,
	})
}

func textUpdate(updateID, messageID int64, chat domain.TelegramChat, user int64, text string) telegram.Update {
	return telegram.Update{UpdateID: updateID, Message: &telegram.Message{
		MessageID: messageID,
		From:      &telegram.User{ID: user},
		Chat:      telegram.Chat{ID: int64(chat), Type: "supergroup"},
		Text:      text,
	}}
}

func voiceUpdate(updateID, messageID int64, chat domain.TelegramChat, user int64, fileID, caption string) telegram.Update {
	return telegram.Update{UpdateID: updateID, Message: &telegram.Message{
		MessageID: messageID,
		From:      &telegram.User{ID: user},
		Chat:      telegram.Chat{ID: int64(chat), Type: "supergroup"},
		Voice:     &telegram.Voice{FileID: fileID, Duration: 4, MimeType: "audio/ogg", FileSize: 10342},
		Caption:   caption,
	}}
}

func TestHandler_VoiceNoteOfAnAllowedSender_GoesToTheIntakeWithItsFileAndCaption(t *testing.T) {
	for name, caption := range map[string]string{"with_caption": "about the list", "without_caption": ""} {
		t.Run(name, func(t *testing.T) {
			intake := &takenMessages{}
			h := newHandler(intake)

			h.Update(context.Background(), voiceUpdate(9001, 42, gizmosChat, allowedUser, voiceFile, caption))
			h.Wait()

			want := controllertelegram.Message{Chat: gizmosChat, ID: 42, UserID: allowedUser, Text: caption, VoiceFileID: voiceFile, VoiceMimeType: "audio/ogg"}
			if taken := intake.Taken(); len(taken) != 1 || taken[0] != want {
				t.Fatalf("intake got %+v, want only %+v", taken, want)
			}
		})
	}
}

func TestHandler_DroppedVoiceNote_ReachesNothingWhileTheNextAllowedVoiceNoteDoes(t *testing.T) {
	cases := map[string]telegram.Update{
		"forwarded": func() telegram.Update {
			u := voiceUpdate(9001, 41, widgetsChat, allowedUser, voiceFile, "")
			u.Message.ForwardOrigin = &telegram.MessageOrigin{Type: "user"}
			return u
		}(),
		"bot_sender": func() telegram.Update {
			u := voiceUpdate(9001, 41, widgetsChat, allowedUser, voiceFile, "")
			u.Message.From.IsBot = true
			return u
		}(),
		"sender_not_allowed": voiceUpdate(9001, 41, widgetsChat, strangerUser, voiceFile, ""),
		"chat_not_mapped":    voiceUpdate(9001, 41, unmappedChat, allowedUser, voiceFile, ""),
		"caption_without_voice_note": func() telegram.Update {
			u := voiceUpdate(9001, 41, widgetsChat, allowedUser, voiceFile, "look at this photo")
			u.Message.Voice = nil
			return u
		}(),
	}
	for name, dropped := range cases {
		t.Run(name, func(t *testing.T) {
			intake := &takenMessages{}
			h := newHandler(intake)

			h.Update(context.Background(), dropped)
			h.Update(context.Background(), voiceUpdate(9002, 43, widgetsChat, allowedUser, nextFile, ""))
			h.Wait()

			taken := intake.Taken()
			if len(taken) != 1 || taken[0].ID != 43 || taken[0].VoiceFileID != nextFile {
				t.Fatalf("intake got %+v, want only the allowed voice note 43", taken)
			}
		})
	}
}

func TestHandler_AllowedSenderInAMappedChat_GoesToTheIntakeWithItsQuote(t *testing.T) {
	intake := &takenMessages{}
	h := newHandler(intake)
	u := textUpdate(9001, 42, gizmosChat, allowedUser, "add a dark mode")
	u.Message.ReplyToMessage = &telegram.Message{MessageID: 41, From: &telegram.User{ID: allowedUser}, Text: "Which screen?"}

	h.Update(context.Background(), u)
	h.Wait()

	want := controllertelegram.Message{Chat: gizmosChat, ID: 42, UserID: allowedUser, Text: "add a dark mode", Quote: "Which screen?"}
	if taken := intake.Taken(); len(taken) != 1 || taken[0] != want {
		t.Fatalf("intake got %+v, want only %+v", taken, want)
	}
}

func TestHandler_DroppedUpdate_ReachesNothingWhileTheNextAllowedOneDoes(t *testing.T) {
	cases := map[string]telegram.Update{
		"sender_not_allowed": textUpdate(9001, 41, widgetsChat, strangerUser, "add a dark mode"),
		"chat_not_mapped":    textUpdate(9001, 41, unmappedChat, allowedUser, "add a dark mode"),
		"bot_sender": func() telegram.Update {
			u := textUpdate(9001, 41, widgetsChat, allowedUser, "add a dark mode")
			u.Message.From.IsBot = true
			return u
		}(),
		"no_text":          textUpdate(9001, 41, widgetsChat, allowedUser, ""),
		"not_a_message":    {UpdateID: 9001},
		"no_sender": func() telegram.Update {
			u := textUpdate(9001, 41, widgetsChat, allowedUser, "add a dark mode")
			u.Message.From = nil
			return u
		}(),
	}
	for name, dropped := range cases {
		t.Run(name, func(t *testing.T) {
			intake := &takenMessages{}
			h := newHandler(intake)

			h.Update(context.Background(), dropped)
			h.Update(context.Background(), textUpdate(9002, 43, widgetsChat, allowedUser, "the allowed one"))
			h.Wait()

			taken := intake.Taken()
			if len(taken) != 1 || taken[0].ID != 43 || taken[0].Text != "the allowed one" {
				t.Fatalf("intake got %+v, want only the allowed message 43", taken)
			}
		})
	}
}

// scriptedUpdates answers each poll with the next step: an error or updates; after the script it blocks until ctx ends.
type scriptedUpdates struct {
	mu      sync.Mutex
	steps   []pollStep
	offsets []int64
	times   []time.Time
}

type pollStep struct {
	updates []telegram.Update
	err     error
}

func (s *scriptedUpdates) Updates(ctx context.Context, offset int64, _ time.Duration) ([]telegram.Update, error) {
	s.mu.Lock()
	s.offsets = append(s.offsets, offset)
	s.times = append(s.times, time.Now())
	if len(s.steps) > 0 {
		step := s.steps[0]
		s.steps = s.steps[1:]
		s.mu.Unlock()
		return step.updates, step.err
	}
	s.mu.Unlock()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *scriptedUpdates) Polls() ([]int64, []time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.offsets...), append([]time.Time(nil), s.times...)
}

// waitFor polls until done reports true or the time is up.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(pollTimeout)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func listen(t *testing.T, updates controllertelegram.IUpdates, h *controllertelegram.Handler, backoff controllertelegram.Backoff) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- controllertelegram.Listen(ctx, updates, h, backoff) }()
	t.Cleanup(cancel)
	return cancel, done
}

func stopped(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Listen returned %v at shutdown, want nil", err)
		}
	case <-time.After(pollTimeout):
		t.Fatal("Listen did not return after its context ended")
	}
}

func TestListen_TelegramBackAfterFailures_TakesTheNextMessageWithAGrowingPause(t *testing.T) {
	const first = 15 * time.Millisecond
	unreachable := errors.New("telegram getUpdates: dial tcp: connection refused")
	updates := &scriptedUpdates{steps: []pollStep{
		{err: unreachable},
		{err: unreachable},
		{err: unreachable},
		{updates: []telegram.Update{textUpdate(9001, 42, widgetsChat, allowedUser, "add a dark mode")}},
	}}
	intake := &takenMessages{}
	h := newHandler(intake)

	cancel, done := listen(t, updates, h, controllertelegram.Backoff{First: first, Max: time.Second})

	waitFor(t, "the message after the failures", func() bool { return len(intake.Taken()) == 1 })
	waitFor(t, "the poll after the message", func() bool { offsets, _ := updates.Polls(); return len(offsets) >= 5 })
	stopped(t, cancel, done)
	h.Wait()
	offsets, times := updates.Polls()
	if offsets[4] != 9002 {
		t.Fatalf("offsets = %v, want 9002 after update 9001: Telegram would send the message again", offsets)
	}
	for n, want := range []time.Duration{first, 2 * first, 4 * first} {
		if gap := times[n+1].Sub(times[n]); gap < want {
			t.Fatalf("pause %d after a failure = %s, want at least %s", n+1, gap, want)
		}
	}
	if taken := intake.Taken(); taken[0].ID != 42 || taken[0].Text != "add a dark mode" {
		t.Fatalf("intake got %+v", taken)
	}
}

func TestListen_TelegramDownTheWholeTime_KeepsTryingAndStopsCleanly(t *testing.T) {
	updates := &failingUpdates{err: errors.New("telegram getUpdates: 502 Bad Gateway")}
	h := newHandler(&takenMessages{})

	cancel, done := listen(t, updates, h, controllertelegram.Backoff{First: 5 * time.Millisecond, Max: 20 * time.Millisecond})

	waitFor(t, "three polls", func() bool { return updates.Count() >= 3 })
	stopped(t, cancel, done)
}

// failingUpdates fails every poll.
type failingUpdates struct {
	mu    sync.Mutex
	err   error
	count int
}

func (f *failingUpdates) Updates(context.Context, int64, time.Duration) ([]telegram.Update, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count++
	return nil, f.err
}

func (f *failingUpdates) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count
}
