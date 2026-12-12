package tests

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const inboxRunKey = domain.IssueKey("ACM-5")

// inboxRuns is a fake run store with one active run.
type inboxRuns struct{ run domain.Run }

func (r inboxRuns) FindByKey(context.Context, domain.IssueKey) (domain.Run, error) { return r.run, nil }
func (r inboxRuns) ListActive(context.Context) ([]domain.Run, error)             { return []domain.Run{r.run}, nil }

// runRoom is a fake run session: its screen, and the lines typed into it.
type runRoom struct {
	mu     sync.Mutex
	screen string
	typed  []string
	harness string
}

func (r *runRoom) Realized(context.Context, string) (bool, error) { return true, nil }
func (r *runRoom) Harness(context.Context, string) (string, error) {
	if r.harness != "" {
		return r.harness, nil
	}
	return "claude", nil
}

func (r *runRoom) Text(context.Context, string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.screen, nil
}

func (r *runRoom) Type(_ context.Context, _ string, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if text != "\r" {
		r.typed = append(r.typed, text)
	}
	return nil
}

func (r *runRoom) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.typed...)
}

type runInboxFixture struct {
	run   domain.Run
	room  *runRoom
	now   time.Time
	inbox *usecase.RunInbox
}

func newRunInboxFixture(t *testing.T) *runInboxFixture {
	f := &runInboxFixture{
		run:  domain.Run{IssueKey: inboxRunKey, SessionID: "sess-5", WorktreeBase: t.TempDir(), Phase: "implementing"},
		room: &runRoom{screen: "bypass permissions on\n" + screenWithInput("")},
		now:  time.Now(),
	}
	f.inbox = usecase.NewRunInbox(usecase.RunInboxData{
		Runs: inboxRuns{run: f.run}, Sessions: f.room, Tick: time.Second, Now: func() time.Time { return f.now },
	})
	return f
}

func TestRunInbox_TheWaiterTakesEveryWaitingLineAndEmptiesTheInbox(t *testing.T) {
	f := newRunInboxFixture(t)
	require.NoError(t, f.inbox.Put(f.run, "owner message one"))
	require.NoError(t, f.inbox.Put(f.run, "owner message two"))

	lines, err := f.inbox.Take(context.Background(), inboxRunKey)

	require.NoError(t, err)
	require.Equal(t, "owner message one\nowner message two", lines)
	require.Empty(t, inboxLines(t, f.run.WorktreeBase))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = f.inbox.Take(ctx, inboxRunKey)
	require.ErrorIs(t, err, context.DeadlineExceeded, "an empty inbox waits")
}

func TestRunInbox_ALineWithNoWaiterTypesTheRunsWakeLineAfterAMinute(t *testing.T) {
	f := newRunInboxFixture(t)
	require.NoError(t, f.inbox.Put(f.run, "owner message"))

	f.inbox.Pump(context.Background())
	require.Empty(t, f.room.lines(), "a fresh line waits for the waiter")

	f.now = f.now.Add(2 * time.Minute)
	f.inbox.Pump(context.Background())
	require.Len(t, f.room.lines(), 1)
	require.Contains(t, f.room.lines()[0], "autopilot inbox wait --run ACM-5")
	require.Equal(t, []string{"owner message"}, inboxLines(t, f.run.WorktreeBase), "the line itself stays for the waiter")
}

func TestRunInbox_TheOwnersDraftInARunSessionHoldsTheWakeLine(t *testing.T) {
	f := newRunInboxFixture(t)
	f.room.screen = "bypass permissions on\n" + screenWithInput("stop after the gate")
	require.NoError(t, f.inbox.Put(f.run, "owner message"))

	f.now = f.now.Add(2 * time.Minute)
	f.inbox.Pump(context.Background())

	require.Empty(t, f.room.lines())
}

func TestRunInbox_OpenCodeDeviceFooterPreservesTheDraftGuard(t *testing.T) {
	t.Parallel()
	for _, draft := range []string{"", "stop after the gate", "cpu 99%"} {
		t.Run(fmt.Sprintf("draft %q", draft), func(t *testing.T) {
			t.Parallel()
			f := newRunInboxFixture(t)
			f.room.harness = "opencode"
			f.room.screen = strings.Replace(openCodeDeviceScreen, "\n  ┃\n  ┃\n  ┃\n", fmt.Sprintf("\n  ┃\n  ┃  %s\n  ┃\n", draft), 1)
			require.NoError(t, f.inbox.Put(f.run, "owner message"))
			f.now = f.now.Add(2 * time.Minute)

			f.inbox.Pump(context.Background())

			if draft == "" {
				require.Len(t, f.room.lines(), 1)
				require.Contains(t, f.room.lines()[0], "autopilot inbox wait --run ACM-5")
			} else {
				require.Empty(t, f.room.lines())
			}
			require.Equal(t, []string{"owner message"}, inboxLines(t, f.run.WorktreeBase))
		})
	}
}

func TestInboxHandler_AWaitThatEndsWithNoLineAsksTheWaiterToAskAgain(t *testing.T) {
	f := newRunInboxFixture(t)
	queue := usecase.NewControlQueue(usecase.ControlQueueData{Sessions: &queuedRoom{}, Projects: priorities{}, Tick: time.Second, Now: time.Now})
	handler := socket.NewInboxHandler(queue, f.inbox)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	resp := handler(ctx, socket.Request{Verb: socket.VerbInbox, Key: string(inboxRunKey)})

	require.Equal(t, socket.CodePending, resp.Code)
}

func TestInboxHandler_AWaiterGetsTheLinesOfItsRun(t *testing.T) {
	f := newRunInboxFixture(t)
	require.NoError(t, f.inbox.Put(f.run, "control room: the gate is fixed; continue the run"))
	handler := socket.NewInboxHandler(nil, f.inbox)

	resp := handler(context.Background(), socket.Request{Verb: socket.VerbInbox, Key: string(inboxRunKey)})

	require.Equal(t, socket.CodeOK, resp.Code)
	require.Equal(t, "control room: the gate is fixed; continue the run", resp.Output)
}
