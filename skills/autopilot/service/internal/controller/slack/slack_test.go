package controllerslack_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
	"github.com/stretchr/testify/require"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/tests"
)

const (
	owner   = "UOWNER"
	channel = "C1"
)

type recorder struct {
	mu      sync.Mutex
	tops    []controllerslack.Message
	replies []controllerslack.Message
	cancels []controllerslack.CancelClick
	merges  []controllerslack.MergeClick
	tests   []controllerslack.TestClick
	stops   []controllerslack.StopTestClick
	mains   []controllerslack.StopMainTestClick

	replaces     []controllerslack.TestClick
	mainReplaces []controllerslack.ReplaceMainTestClick
	mainStarts   []controllerslack.ReplaceMainTestClick

	bugFixes   []controllerslack.BugClick
	bugCancels []controllerslack.BugClick

	boardMerges []controllerslack.BoardMergeClick
	boardStops  []controllerslack.BoardStopTestClick

	reviews []controllerslack.ReviewClick
}

func (r *recorder) Decide(_ context.Context, c controllerslack.ReviewClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reviews = append(r.reviews, c)
	return nil
}

func (r *recorder) reviewClicks() []controllerslack.ReviewClick {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]controllerslack.ReviewClick(nil), r.reviews...)
}

func (r *recorder) MergeClick(_ context.Context, c controllerslack.BoardMergeClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.boardMerges = append(r.boardMerges, c)
	return nil
}

func (r *recorder) StopTestClick(_ context.Context, c controllerslack.BoardStopTestClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.boardStops = append(r.boardStops, c)
	return nil
}

func (r *recorder) boardClicks() ([]controllerslack.BoardMergeClick, []controllerslack.BoardStopTestClick) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]controllerslack.BoardMergeClick(nil), r.boardMerges...), append([]controllerslack.BoardStopTestClick(nil), r.boardStops...)
}

func (r *recorder) NewRequest(_ context.Context, m controllerslack.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tops = append(r.tops, m)
	return nil
}

func (r *recorder) ThreadReply(_ context.Context, m controllerslack.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.replies = append(r.replies, m)
	return nil
}

func (r *recorder) FixBugs(_ context.Context, c controllerslack.BugClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bugFixes = append(r.bugFixes, c)
	return nil
}

func (r *recorder) CancelBugs(_ context.Context, c controllerslack.BugClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bugCancels = append(r.bugCancels, c)
	return nil
}

func (r *recorder) ReplaceMainTest(_ context.Context, c controllerslack.ReplaceMainTestClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mainReplaces = append(r.mainReplaces, c)
	return nil
}

func (r *recorder) StartMainTest(_ context.Context, c controllerslack.ReplaceMainTestClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mainStarts = append(r.mainStarts, c)
	return nil
}

func (r *recorder) ReplaceClick(_ context.Context, c controllerslack.TestClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.replaces = append(r.replaces, c)
	return nil
}

func (r *recorder) replaceClicks() ([]controllerslack.TestClick, []controllerslack.ReplaceMainTestClick) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]controllerslack.TestClick(nil), r.replaces...), append([]controllerslack.ReplaceMainTestClick(nil), r.mainReplaces...)
}

func (r *recorder) Cancel(_ context.Context, c controllerslack.CancelClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancels = append(r.cancels, c)
	return nil
}

func (r *recorder) Merge(_ context.Context, c controllerslack.MergeClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.merges = append(r.merges, c)
	return nil
}

func (r *recorder) Test(_ context.Context, c controllerslack.TestClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tests = append(r.tests, c)
	return nil
}

func (r *recorder) StopClick(_ context.Context, c controllerslack.StopTestClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stops = append(r.stops, c)
	return nil
}

func (r *recorder) StopMainClick(_ context.Context, c controllerslack.StopMainTestClick) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mains = append(r.mains, c)
	return nil
}

func (r *recorder) stopMainClicks() []controllerslack.StopMainTestClick {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]controllerslack.StopMainTestClick(nil), r.mains...)
}

func (r *recorder) stopClicks() []controllerslack.StopTestClick {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]controllerslack.StopTestClick(nil), r.stops...)
}

func (r *recorder) testClicks() []controllerslack.TestClick {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]controllerslack.TestClick(nil), r.tests...)
}

func (r *recorder) mergeClicks() []controllerslack.MergeClick {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]controllerslack.MergeClick(nil), r.merges...)
}

func (r *recorder) counts() (int, int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.tops), len(r.replies), len(r.cancels)
}

func newHandler(rec *recorder) *controllerslack.Handler {
	return controllerslack.NewHandler(context.Background(), controllerslack.HandlerData{
		OwnerID: owner, ChannelIDs: []string{channel}, Intake: rec, Canceller: rec, Merger: rec, Tester: rec, Board: rec, Reviewer: rec,
	})
}

func msgEvent(m slackevents.MessageEvent) socketmode.Event {
	return socketmode.Event{
		Type:    socketmode.EventTypeEventsAPI,
		Request: &socketmode.Request{EnvelopeID: "env-m"},
		Data: slackevents.EventsAPIEvent{
			Type:       slackevents.CallbackEvent,
			InnerEvent: slackevents.EventsAPIInnerEvent{Type: "message", Data: &m},
		},
	}
}

func click(user, ch, value string) socketmode.Event {
	return clickOn(slackpost.CancelAction, user, ch, value)
}

func clickOn(actionID, user, ch, value string) socketmode.Event {
	cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions}
	cb.User.ID = user
	cb.Channel.ID = ch
	cb.Message.Timestamp = "5.5"
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{ActionID: actionID, Value: value}}
	return socketmode.Event{Type: socketmode.EventTypeInteractive, Request: &socketmode.Request{EnvelopeID: "env-c"}, Data: cb}
}

// run feeds events through Listen and waits until the handler finished all work.
func run(t *testing.T, h *controllerslack.Handler, evts ...socketmode.Event) *tests.FakeSocket {
	t.Helper()
	sock := tests.NewFakeSocket()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- controllerslack.Listen(ctx, sock, sock.Events, h) }()
	for _, e := range evts {
		sock.Events <- e
	}
	require.Eventually(t, func() bool { return len(sock.Events) == 0 }, time.Second, time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	h.Wait()
	return sock
}

func TestListen_OwnerTopLevelMessageStartsIntake(t *testing.T) {
	rec := &recorder{}

	sock := run(t, newHandler(rec), msgEvent(slackevents.MessageEvent{User: owner, Channel: channel, Text: "add x", TimeStamp: "1.1"}))

	tops, replies, _ := rec.counts()
	require.Equal(t, 1, tops)
	require.Zero(t, replies)
	require.Equal(t, controllerslack.Message{ChannelID: channel, UserID: owner, Text: "add x", TS: "1.1"}, rec.tops[0])
	require.Equal(t, []string{"env-m"}, sock.Acks())
}

func TestListen_OwnerMessageWithContentSubtypeGoesToNewRequests(t *testing.T) {
	for _, subtype := range []string{"file_share", "me_message"} {
		t.Run(subtype, func(t *testing.T) {
			rec := &recorder{}

			run(t, newHandler(rec), msgEvent(slackevents.MessageEvent{User: owner, Channel: channel, Text: "fix this", TimeStamp: "1.1", SubType: subtype}))

			tops, replies, _ := rec.counts()
			require.Equal(t, 1, tops)
			require.Zero(t, replies)
			require.Equal(t, controllerslack.Message{ChannelID: channel, UserID: owner, Text: "fix this", TS: "1.1"}, rec.tops[0])
		})
	}
}

func TestListen_MessageOfAnyChannelMemberGoesToNewRequests(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), msgEvent(slackevents.MessageEvent{User: "UMEMBER", Channel: channel, Text: "test", TimeStamp: "1.1", SubType: "file_share"}))

	tops, _, _ := rec.counts()
	require.Equal(t, 1, tops)
	require.Equal(t, "UMEMBER", rec.tops[0].UserID)
}

func TestListen_OwnerThreadBroadcastGoesToReplies(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), msgEvent(slackevents.MessageEvent{User: owner, Channel: channel, Text: "yes", TimeStamp: "2.2", ThreadTimeStamp: "1.1", SubType: "thread_broadcast"}))

	tops, replies, _ := rec.counts()
	require.Zero(t, tops)
	require.Equal(t, 1, replies)
}

func TestListen_OwnerThreadReplyGoesToReplies(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), msgEvent(slackevents.MessageEvent{User: owner, Channel: channel, Text: "yes", TimeStamp: "2.2", ThreadTimeStamp: "1.1"}))

	tops, replies, _ := rec.counts()
	require.Zero(t, tops)
	require.Equal(t, 1, replies)
	require.Equal(t, "1.1", rec.replies[0].ThreadTS)
}

func TestListen_IgnoredMessages(t *testing.T) {
	tests := []struct {
		name string
		m    slackevents.MessageEvent
	}{
		{name: "no user", m: slackevents.MessageEvent{Channel: channel, TimeStamp: "1.1"}},
		{name: "member in another channel", m: slackevents.MessageEvent{User: "UMEMBER", Channel: "C9", TimeStamp: "1.1"}},
		{name: "other channel", m: slackevents.MessageEvent{User: owner, Channel: "C9", TimeStamp: "1.1"}},
		{name: "edit", m: slackevents.MessageEvent{User: owner, Channel: channel, TimeStamp: "1.1", SubType: "message_changed"}},
		{name: "delete", m: slackevents.MessageEvent{User: owner, Channel: channel, TimeStamp: "1.1", SubType: "message_deleted"}},
		{name: "channel join", m: slackevents.MessageEvent{User: owner, Channel: channel, TimeStamp: "1.1", SubType: "channel_join"}},
		{name: "bot message", m: slackevents.MessageEvent{User: owner, Channel: channel, TimeStamp: "1.1", BotID: "B1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recorder{}

			run(t, newHandler(rec), msgEvent(tt.m))

			tops, replies, cancels := rec.counts()
			require.Zero(t, tops+replies+cancels)
		})
	}
}

func TestListen_CancelClickGating(t *testing.T) {
	tests := []struct {
		name, user, channel string
		want                int
	}{
		{name: "owner in the product channel", user: owner, channel: channel, want: 1},
		{name: "a channel member", user: "UOTHER", channel: channel, want: 1},
		{name: "owner in another channel", user: owner, channel: "C9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recorder{}

			sock := run(t, newHandler(rec), click(tt.user, tt.channel, "ACME-1"))

			_, _, cancels := rec.counts()
			require.Equal(t, tt.want, cancels)
			require.Equal(t, []string{"env-c"}, sock.Acks())
			if tt.want == 1 && tt.user == owner {
				require.Equal(t, controllerslack.CancelClick{IssueKey: "ACME-1", ChannelID: channel, MessageTS: "5.5"}, rec.cancels[0])
			}
		})
	}
}

func TestListen_ConnectionDropReturnsError(t *testing.T) {
	sock := tests.NewFakeSocket()
	h := newHandler(&recorder{})
	done := make(chan error, 1)
	go func() { done <- controllerslack.Listen(t.Context(), sock, sock.Events, h) }()

	sock.Drop()

	require.ErrorContains(t, <-done, "slack connection ended")
}

func TestBlockActions_OwnerMergeClickSplitsTheValue(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), clickOn(slackpost.MergeAction, owner, channel, "ACME-1 https://github.com/o/r/pull/7"))

	require.Equal(t, []controllerslack.MergeClick{{IssueKey: "ACME-1", PRURL: "https://github.com/o/r/pull/7", ChannelID: channel, MessageTS: "5.5"}}, rec.mergeClicks())
}

func TestBlockActions_OwnerTestClickSplitsTheValue(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), clickOn(slackpost.TestAction, owner, channel, "ACME-1 https://github.com/o/r/pull/7"))

	require.Equal(t, []controllerslack.TestClick{{IssueKey: "ACME-1", PRURL: "https://github.com/o/r/pull/7", ChannelID: channel}}, rec.testClicks())
}

func TestBlockActions_OwnerStopTestClickSplitsTheValue(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), clickOn(slackpost.StopTestAction, owner, channel, "ACME-1 acme-api"))

	require.Equal(t, []controllerslack.StopTestClick{{IssueKey: "ACME-1", Repo: "acme-api", ChannelID: channel}}, rec.stopClicks())
}

func TestBlockActions_OwnerStopMainTestClickSplitsTheValue(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), clickOn(slackpost.StopMainTestAction, owner, channel, "1700000000.000100 acme-web"))

	require.Equal(t, []controllerslack.StopMainTestClick{{ThreadTS: "1700000000.000100", Repo: "acme-web", ChannelID: channel, MessageTS: "5.5"}}, rec.stopMainClicks())
}

func TestBlockActions_OwnerReplaceClicksSplitTheValue(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec),
		clickOn(slackpost.ReplaceTestAction, owner, channel, "ACME-7 https://github.com/acme/web/pull/3"),
		clickOn(slackpost.ReplaceMainTestAction, owner, channel, "1700000000.000100 acme-web"))

	replaces, mainReplaces := rec.replaceClicks()
	require.Equal(t, []controllerslack.TestClick{{IssueKey: "ACME-7", PRURL: "https://github.com/acme/web/pull/3", ChannelID: channel}}, replaces)
	require.Equal(t, []controllerslack.ReplaceMainTestClick{{ThreadTS: "1700000000.000100", Repo: "acme-web", ChannelID: channel}}, mainReplaces)
}

func TestBlockActions_StartMainTestClickOfAChannelMemberSplitsTheValue(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), clickOn(slackpost.StartMainTestAction, "U-MEMBER", channel, "1700000000.000100 acme-web"))

	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Equal(t, []controllerslack.ReplaceMainTestClick{{ThreadTS: "1700000000.000100", Repo: "acme-web", ChannelID: channel}}, rec.mainStarts)
}

func TestBlockActions_OwnerBugClicksSplitTheValue(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec),
		clickOn(slackpost.FixBugsAction, owner, channel, "1700000000.000100 ACME-7"),
		clickOn(slackpost.CancelBugsAction, owner, channel, "1700000000.000100 ACME-8"))

	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Equal(t, []controllerslack.BugClick{{ThreadTS: "1700000000.000100", IssueKey: "ACME-7", ChannelID: channel, MessageTS: "5.5"}}, rec.bugFixes)
	require.Equal(t, []controllerslack.BugClick{{ThreadTS: "1700000000.000100", IssueKey: "ACME-8", ChannelID: channel, MessageTS: "5.5"}}, rec.bugCancels)
}

func TestBlockActions_BugClickOfAChannelMemberCounts(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), clickOn(slackpost.FixBugsAction, "UMEMBER", channel, "1700000000.000100 ACME-7"))

	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Len(t, rec.bugFixes, 1)
}

func TestBlockActions_TestClickOfAChannelMemberCounts(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), clickOn(slackpost.TestAction, "UMEMBER", channel, "ACME-1 https://github.com/o/r/pull/7"))

	require.Len(t, rec.testClicks(), 1)
}

func TestBlockActions_MergeClickOfAChannelMemberCounts(t *testing.T) {
	rec := &recorder{}

	sock := run(t, newHandler(rec), clickOn(slackpost.MergeAction, "UMEMBER", channel, "ACME-1 https://github.com/o/r/pull/7"))

	require.Len(t, rec.mergeClicks(), 1)
	require.Equal(t, []string{"env-c"}, sock.Acks())
}

func TestBlockActions_ClickWithoutAUserIsIgnored(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec), clickOn(slackpost.MergeAction, "", channel, "ACME-1 https://github.com/o/r/pull/7"))

	require.Empty(t, rec.mergeClicks())
}

func TestBlockActions_ReviewClicksCarryTheKeyReviewPersonAndMessage(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec),
		clickOn(slackpost.LocalReviewApproveAction, "UMEMBER", channel, "ACME-7 5b0d-review"),
		clickOn(slackpost.LocalReviewChangesAction, owner, channel, "ACME-7 5b0d-review"))

	require.ElementsMatch(t, []controllerslack.ReviewClick{
		{IssueKey: "ACME-7", ReviewID: "5b0d-review", UserID: "UMEMBER", ChannelID: channel, MessageTS: "5.5", Approve: true},
		{IssueKey: "ACME-7", ReviewID: "5b0d-review", UserID: owner, ChannelID: channel, MessageTS: "5.5"},
	}, rec.reviewClicks())
}

func TestBlockActions_ReviewClickWithoutAReviewIDOrOutsideTheServedChannelsIsIgnored(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec),
		clickOn(slackpost.LocalReviewApproveAction, owner, channel, "ACME-7"),
		clickOn(slackpost.LocalReviewApproveAction, owner, "C9", "ACME-7 5b0d-review"),
		clickOn(slackpost.LocalReviewApproveAction, "", channel, "ACME-7 5b0d-review"),
		clickOn(slackpost.LocalReviewChangesAction, owner, channel, "ACME-7 6c1e-review"))

	require.Equal(t, []controllerslack.ReviewClick{{IssueKey: "ACME-7", ReviewID: "6c1e-review", UserID: owner, ChannelID: channel, MessageTS: "5.5"}}, rec.reviewClicks())
	require.Empty(t, rec.mergeClicks())
}

// boardClick is a click on a button of a status board: the board is a thread reply, and the button sits in a block.
func boardClick(actionID, value, blockID string) socketmode.Event {
	cb := slack.InteractionCallback{Type: slack.InteractionTypeBlockActions}
	cb.User.ID = owner
	cb.Channel.ID = channel
	cb.Message.Timestamp = "5.5"
	cb.Message.ThreadTimestamp = "4.4"
	cb.Message.Text = "Autopilot status"
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{ActionID: actionID, Value: value, BlockID: blockID}}
	return socketmode.Event{Type: socketmode.EventTypeInteractive, Request: &socketmode.Request{EnvelopeID: "env-c"}, Data: cb}
}

func TestBlockActions_BoardClicksSplitTheValueAndKeepTheRow(t *testing.T) {
	rec := &recorder{}

	run(t, newHandler(rec),
		boardClick(slackpost.BoardMergeAction, "ACME-1 https://github.com/o/r/pull/7", "board-pr-0"),
		boardClick(slackpost.BoardStopTestAction, "ACME-1 acme-web", "board-test"),
		boardClick(slackpost.BoardStopMainTestAction, "1700000000.000100 acme-web", "board-test"),
	)

	merges, stops := rec.boardClicks()
	row := func(blockID string) slackpost.BoardRow {
		return slackpost.BoardRow{ChannelID: channel, TS: "5.5", ThreadTS: "4.4", Text: "Autopilot status", BlockID: blockID}
	}
	require.Equal(t, []controllerslack.BoardMergeClick{{IssueKey: "ACME-1", PRURL: "https://github.com/o/r/pull/7", Row: row("board-pr-0")}}, merges)
	require.ElementsMatch(t, []controllerslack.BoardStopTestClick{
		{IssueKey: "ACME-1", Repo: "acme-web", Row: row("board-test")},
		{ThreadTS: "1700000000.000100", Repo: "acme-web", Row: row("board-test")},
	}, stops)
	require.Empty(t, rec.mergeClicks())
	require.Empty(t, rec.stopClicks())
	require.Empty(t, rec.stopMainClicks())
}

// connection records what Listen tells about the connection.
type connection struct {
	heard []string
	deaf  chan struct{}
}

func (c *connection) Deaf() <-chan struct{} { return c.deaf }
func (c *connection) Heard(string, string)  {}

func (c *connection) Connected() { c.heard = append(c.heard, "connected") }
func (c *connection) Lost()      { c.heard = append(c.heard, "lost") }

func TestListen_TellsWhenTheConnectionComesAndGoes(t *testing.T) {
	c := &connection{}
	h := controllerslack.NewHandler(context.Background(), controllerslack.HandlerData{Connection: c})

	run(t, h, socketmode.Event{Type: socketmode.EventTypeConnected}, socketmode.Event{Type: socketmode.EventTypeDisconnect},
		socketmode.Event{Type: socketmode.EventTypeConnected}, socketmode.Event{Type: socketmode.EventTypeIncomingError})

	require.Equal(t, []string{"connected", "lost", "connected", "lost"}, c.heard)
}

// fails when a connection that Slack stopped feeding is kept for hours
func TestListen_ADeafConnectionIsDialedAgain(t *testing.T) {
	c := &connection{deaf: make(chan struct{}, 1)}
	h := controllerslack.NewHandler(context.Background(), controllerslack.HandlerData{Connection: c})
	sock := tests.NewFakeSocket()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- controllerslack.Listen(ctx, sock, sock.Events, h) }()
	require.Eventually(t, func() bool { return sock.Runs() == 1 }, time.Second, time.Millisecond)

	c.deaf <- struct{}{}

	require.Eventually(t, func() bool { return sock.Runs() == 2 }, time.Second, time.Millisecond)
	cancel()
	require.NoError(t, <-done)
}
