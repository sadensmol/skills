package tests

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

// queuedRoom is a fake control room session of the queue: its agent status, and the lines typed into it.
type queuedRoom struct {
	mu      sync.Mutex
	missing bool
	status  string
	screen  string
	typed   []string
}

func (c *queuedRoom) SessionByName(context.Context, string, string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.missing {
		return "", agterm.ErrNoSession
	}
	return "control", nil
}

func (c *queuedRoom) State(context.Context, string) (agterm.SessionState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return agterm.SessionState{Realized: true, Status: c.status}, nil
}

func (c *queuedRoom) Text(context.Context, string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.screen, nil
}

func (c *queuedRoom) Type(_ context.Context, _ string, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if text != "\r" {
		c.typed = append(c.typed, text)
	}
	return nil
}

func (c *queuedRoom) set(status string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = status
}

func (c *queuedRoom) show(screen string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.screen = screen
}

func (c *queuedRoom) lines() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.typed...)
}

// priorities is a fake project store with a priority per channel.
type priorities map[string]domain.ProjectPriority

func (p priorities) Project(channel string) (config.ProjectLoad, bool) {
	level, ok := p[channel]
	return config.ProjectLoad{Priority: level}, ok
}

type queueFixture struct {
	room     *queuedRoom
	projects priorities
	now      time.Time
	queue    *usecase.ControlQueue
}

func newQueueFixture() *queueFixture {
	f := &queueFixture{
		room:     &queuedRoom{status: "completed"},
		projects: priorities{"game": domain.ProjectHighest, "blog": domain.ProjectNormal, "shop": domain.ProjectNormal},
		now:      time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC),
	}
	f.queue = usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: "acme",
		Sessions:        f.room,
		Projects:        f.projects,
		Tick:            time.Second,
		Now:             func() time.Time { return f.now },
	})
	return f
}

// later moves the clock on and lets the queue look at the control room.
func (f *queueFixture) later(d time.Duration) {
	f.now = f.now.Add(d)
	f.queue.Pump(context.Background())
}

// taken is what the control room's waiter takes now, with no line left: an empty string.
func (f *queueFixture) taken(t *testing.T) []string {
	t.Helper()
	var lines []string
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		line, err := f.queue.Take(ctx)
		cancel()
		if err != nil {
			return lines
		}
		lines = append(lines, line)
	}
}

func TestControlQueue_TheWaiterTakesTheLineAndNothingIsTyped(t *testing.T) {
	f := newQueueFixture()

	require.NoError(t, f.queue.Send(context.Background(), "blog", "request 1"))

	require.Equal(t, []string{"request 1"}, f.taken(t))
	require.Empty(t, f.room.lines(), "the service never types a line into the control room")
}

func TestControlQueue_AWaitingWaiterGetsTheLineWhenItArrives(t *testing.T) {
	f := newQueueFixture()
	got := make(chan string, 1)
	go func() {
		line, err := f.queue.Take(context.Background())
		if err == nil {
			got <- line
		}
	}()

	time.Sleep(50 * time.Millisecond) // let the waiter wait before the line arrives
	require.NoError(t, f.queue.Send(context.Background(), "blog", "request 1"))

	select {
	case line := <-got:
		require.Equal(t, "request 1", line)
	case <-time.After(time.Second):
		t.Fatal("the waiting waiter got no line")
	}
}

func TestControlQueue_TheLineOfAHigherProjectGoesFirst(t *testing.T) {
	f := newQueueFixture()
	ctx := context.Background()
	require.NoError(t, f.queue.Send(ctx, "blog", "blog request"))
	require.NoError(t, f.queue.Send(ctx, "shop", "shop request"))
	require.NoError(t, f.queue.Send(ctx, "game", "game request"))

	require.Equal(t, []string{"game request", "blog request", "shop request"}, f.taken(t))
}

func TestControlQueue_ThePriorityIsReadWhenTheLineIsTaken(t *testing.T) {
	f := newQueueFixture()
	ctx := context.Background()
	require.NoError(t, f.queue.Send(ctx, "game", "game request"))
	require.NoError(t, f.queue.Send(ctx, "blog", "blog request"))

	f.projects["blog"] = domain.ProjectHighest
	f.projects["game"] = domain.ProjectLow

	require.Equal(t, []string{"blog request", "game request"}, f.taken(t))
}

func TestControlQueue_ALineWithNoWaiterTypesTheWakeLineOnceAfterAMinute(t *testing.T) {
	f := newQueueFixture()
	f.room.show(screenWithInput(""))
	require.NoError(t, f.queue.Send(context.Background(), "blog", "request"))

	f.later(50 * time.Second)
	require.Empty(t, f.room.lines())
	f.later(10 * time.Second)
	require.Len(t, f.room.lines(), 1)
	require.Contains(t, f.room.lines()[0], "autopilot inbox wait")
	require.NotContains(t, f.room.lines()[0], "request", "the line itself waits for the waiter")

	f.later(time.Minute)
	require.Len(t, f.room.lines(), 1, "one wake line, not one per tick")
	f.later(5 * time.Minute)
	require.Len(t, f.room.lines(), 2, "a control room that still takes nothing is woken again")
}

func TestControlQueue_ABusyControlRoomGetsNoWakeLine(t *testing.T) {
	f := newQueueFixture()
	f.room.set("active")
	require.NoError(t, f.queue.Send(context.Background(), "blog", "request"))

	f.later(2 * time.Minute)

	require.Empty(t, f.room.lines())
}

func TestControlQueue_TheOwnersDraftInTheInputHoldsTheWakeLine(t *testing.T) {
	f := newQueueFixture()
	f.room.show(screenWithInput("kill tech-95. i just asked 2 tasks for game_"))
	require.NoError(t, f.queue.Send(context.Background(), "game", "request"))

	f.later(time.Minute)
	f.later(time.Minute)
	f.later(time.Minute)
	require.Empty(t, f.room.lines(), "nothing joins the text the owner is typing")

	f.room.show(screenWithInput(""))
	f.later(time.Second)
	require.Len(t, f.room.lines(), 1)
}

func TestControlQueue_AnEmptyInputBoxUnderAnEarlierPromptTakesTheWakeLine(t *testing.T) {
	f := newQueueFixture()
	f.room.show("❯ earlier request\n  ⎿ done\n" + screenWithInput(""))
	require.NoError(t, f.queue.Send(context.Background(), "game", "request"))

	f.later(time.Minute)

	require.Len(t, f.room.lines(), 1)
}

// screenWithInput is the bottom of a Claude Code screen whose input box holds the text; agterm shows the space after
// the prompt mark as a no-break space.
func screenWithInput(text string) string {
	rule := strings.Repeat("─", 60)
	return rule + "\n❯\u00a0" + text + "\n" + rule + "\n  Main · Opus · 66%\n  ⏵⏵ auto mode on\n"
}

func TestControlQueue_NoControlRoomRefusesTheLine(t *testing.T) {
	f := newQueueFixture()
	f.room.missing = true

	require.Error(t, f.queue.Send(context.Background(), "blog", "request"))
}


func TestControlQueue_TheSameLineWaitsOnce(t *testing.T) {
	f := newQueueFixture()
	require.NoError(t, f.queue.Send(context.Background(), "blog", "request 1"))
	require.NoError(t, f.queue.Send(context.Background(), "blog", "request 1"))

	require.Equal(t, []string{"request 1"}, f.taken(t))
}

func TestControlQueue_AControlRoomWithNoWaiterNeedsAnIdleInputEvenAfterTheBusyWait(t *testing.T) {
	f := newQueueFixture()
	f.room.set("active")
	require.NoError(t, f.queue.Send(context.Background(), "blog", "request"))

	f.later(3 * time.Minute)

	require.Empty(t, f.room.lines(), "an unknown screen must hold the wake line")
	f.room.show(fmt.Sprintf("%s\nesc to interrupt", screenWithInput("")))
	f.later(time.Second)
	require.Empty(t, f.room.lines(), "a busy turn must hold the wake line")
	f.room.show(screenWithInput(""))
	f.later(time.Second)
	require.Len(t, f.room.lines(), 1, "a stale active status may recover only at an idle empty input")
}
