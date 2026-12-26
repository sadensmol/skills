package tests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

// missedStore knows the top-level messages that the service took in, and the ones in work.
type missedStore struct {
	taken map[string]bool
	kept  []domain.TakenMessage
}

func (s *missedStore) Find(_ context.Context, channelID, ts string) (domain.IntakeRequest, error) {
	if s.taken[channelID+"|"+ts] {
		return domain.IntakeRequest{ChannelID: channelID, RequestTS: ts}, nil
	}
	return domain.IntakeRequest{}, fmt.Errorf("request %s: %w", ts, domain.ErrNotFound)
}

func (s *missedStore) Kept(context.Context, time.Time) ([]domain.TakenMessage, error) {
	return s.kept, nil
}

// missedIntake records the messages that are taken in.
type missedIntake struct {
	top, replies []controllerslack.Message
	fail         error
}

func (i *missedIntake) NewRequest(_ context.Context, m controllerslack.Message) error {
	i.top = append(i.top, m)
	return i.fail
}

func (i *missedIntake) ThreadReply(_ context.Context, m controllerslack.Message) error {
	i.replies = append(i.replies, m)
	return i.fail
}

type missedFixture struct {
	t      *testing.T
	slack  *FakeSlack
	store  *missedStore
	intake *missedIntake
	missed *usecase.Missed
	file   string
	now    time.Time
}

const missedChannel = "C1"

func newMissedFixture(t *testing.T) *missedFixture {
	f := &missedFixture{
		t: t, slack: NewFakeSlack(t), store: &missedStore{taken: map[string]bool{}}, intake: &missedIntake{},
		file: filepath.Join(t.TempDir(), "slack-heard"),
		now:  time.Date(2026, 12, 11, 9, 11, 0, 0, time.UTC),
	}
	f.missed = usecase.NewMissed(usecase.MissedData{
		Slack: slackpost.NewPoster(f.slack.API()), Requests: f.store, Intake: f.intake,
		ChannelIDs: []string{missedChannel}, File: f.file, Tick: time.Second, Now: func() time.Time { return f.now },
	})
	return f
}

// heardAgo records that the service listened to Slack last this long ago.
func (f *missedFixture) heardAgo(d time.Duration) {
	require.NoError(f.t, os.WriteFile(f.file, []byte(f.now.Add(-d).Format(time.RFC3339)), 0o600))
}

func (f *missedFixture) ts(ago time.Duration) string {
	return fmt.Sprintf("%d.000100", f.now.Add(-ago).Unix())
}

// connect is a new connection whose own events had their time.
func (f *missedFixture) connect() error {
	f.missed.Connected()
	f.now = f.now.Add(15 * time.Second)
	return f.missed.Look(f.t.Context())
}

func (f *missedFixture) history(messages ...string) {
	f.slack.History = map[string][]string{missedChannel: messages}
}

func (f *missedFixture) plain(ago time.Duration, text, more string) string {
	return fmt.Sprintf(`{"type":"message","user":"U1","text":%q,"ts":%q%s}`, text, f.ts(ago), more)
}

func TestMissed_AVoiceMessageSentWhileTheServiceWasDownIsTakenIn(t *testing.T) {
	f := newMissedFixture(t)
	f.heardAgo(40 * time.Minute)
	ts := f.ts(20 * time.Minute)
	f.history(f.plain(20*time.Minute, "", `,"subtype":"file_share","files":[{"name":"clip.m4a","mimetype":"audio/mp4","url_private_download":"https://files/clip"}]`))

	require.NoError(t, f.connect())

	require.Equal(t, []controllerslack.Message{{
		ChannelID: missedChannel, UserID: "U1", TS: ts,
		Files: []controllerslack.File{{Name: "clip.m4a", Mimetype: "audio/mp4", URL: "https://files/clip"}},
	}}, f.intake.top)
}

func TestMissed_AReplyInAnOlderThreadIsTakenIn(t *testing.T) {
	f := newMissedFixture(t)
	f.heardAgo(40 * time.Minute)
	thread, reply := f.ts(48*time.Hour), f.ts(20*time.Minute)
	first := f.plain(48*time.Hour, "add x", fmt.Sprintf(`,"reply_count":2,"latest_reply":%q`, reply))
	f.history(first)
	f.slack.Threads = map[string][]string{missedChannel + "|" + thread: {
		first, f.plain(47*time.Hour, "an old answer", ""), f.plain(20*time.Minute, "yes", ""),
	}}

	require.NoError(t, f.connect())

	require.Equal(t, []controllerslack.Message{{ChannelID: missedChannel, UserID: "U1", Text: "yes", TS: reply, ThreadTS: thread}}, f.intake.replies)
	require.Empty(t, f.intake.top)
}

func TestMissed_WhatTheServiceKnowsIsLeftAlone(t *testing.T) {
	f := newMissedFixture(t)
	f.heardAgo(40 * time.Minute)
	f.store.taken[missedChannel+"|"+f.ts(11*time.Minute)] = true
	f.store.kept = []domain.TakenMessage{{ChannelID: missedChannel, TS: f.ts(12 * time.Minute)}}
	f.history(
		f.plain(10*time.Minute, "seen", `,"reactions":[{"name":"eyes","count":1}]`),
		f.plain(11*time.Minute, "a request", ""),
		f.plain(12*time.Minute, "in work", ""),
		f.plain(13*time.Minute, "a bot", `,"bot_id":"B1"`),
		f.plain(14*time.Minute, "joined", `,"subtype":"channel_join"`),
		f.plain(90*time.Minute, "from before", ""),
	)

	require.NoError(t, f.connect())

	require.Empty(t, f.intake.top)
}

func TestMissed_TheFirstStartEverTakesNothingIn(t *testing.T) {
	f := newMissedFixture(t)
	f.history(f.plain(20*time.Minute, "an old message", ""))

	require.NoError(t, f.connect())

	require.Empty(t, f.intake.top)
	require.FileExists(t, f.file)
}

func TestMissed_AFailedReadIsTriedAgainFromTheSameTime(t *testing.T) {
	f := newMissedFixture(t)
	f.heardAgo(40 * time.Minute)
	f.history(f.plain(20*time.Minute, "hello", ""))
	f.slack.RejectHistory = "internal_error"
	require.Error(t, f.connect())

	f.slack.RejectHistory = ""
	require.NoError(t, f.missed.Look(t.Context()))

	require.Len(t, f.intake.top, 1)
}

func TestMissed_AMessageThatFailsDoesNotStopTheOthers(t *testing.T) {
	f := newMissedFixture(t)
	f.heardAgo(40 * time.Minute)
	f.intake.fail = errors.New("no")
	f.history(f.plain(20*time.Minute, "one", ""), f.plain(19*time.Minute, "two", ""))

	require.NoError(t, f.connect())

	require.Len(t, f.intake.top, 2)
}

func TestMissed_WithoutAConnectionNothingIsRecorded(t *testing.T) {
	f := newMissedFixture(t)
	require.NoError(t, f.connect())
	before, err := os.ReadFile(f.file)
	require.NoError(t, err)

	f.missed.Lost()
	f.now = f.now.Add(time.Hour)
	f.history(f.plain(30*time.Minute, "sent while the connection was lost", ""))
	require.NoError(t, f.missed.Look(t.Context()))

	after, err := os.ReadFile(f.file)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoError(t, f.connect())
	require.Len(t, f.intake.top, 1)
}

func TestMissed_OneConnectionCatchesUpOnce(t *testing.T) {
	f := newMissedFixture(t)
	f.heardAgo(40 * time.Minute)
	f.history(f.plain(20*time.Minute, "hello", ""))
	require.NoError(t, f.connect())

	require.NoError(t, f.missed.Look(t.Context()))

	require.Len(t, f.intake.top, 1)
}

// fails when a live connection that Slack stopped feeding keeps the heard record moving and nobody dials again
func TestMissed_AMessageThatALiveConnectionMissedIsTakenInAndTheConnectionIsDialedAgain(t *testing.T) {
	f := newMissedFixture(t)
	f.heardAgo(time.Minute)
	require.NoError(t, f.connect())
	f.now = f.now.Add(3 * time.Minute)
	f.history(f.plain(2*time.Minute, "test ivms777", ""))

	require.NoError(t, f.missed.Look(t.Context()))

	require.Len(t, f.intake.top, 1)
	select {
	case <-f.missed.Deaf():
	default:
		t.Fatal("the deaf connection is not dialed again")
	}
}

func TestMissed_ALiveConnectionThatHeardEverythingIsKept(t *testing.T) {
	f := newMissedFixture(t)
	f.heardAgo(time.Minute)
	require.NoError(t, f.connect())
	f.now = f.now.Add(3 * time.Minute)
	f.history(f.plain(2*time.Minute, "heard live but not taken in", ""))
	f.missed.Heard(missedChannel, f.ts(2*time.Minute))

	require.NoError(t, f.missed.Look(t.Context()))

	require.Empty(t, f.intake.top)
	select {
	case <-f.missed.Deaf():
		t.Fatal("a connection that heard everything is dialed again")
	default:
	}
}
