package tests

import (
	"context"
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

func TestControlQueue_AnIdleControlRoomGetsTheLineAtOnce(t *testing.T) {
	f := newQueueFixture()

	require.NoError(t, f.queue.Send(context.Background(), "blog", "request 1"))

	require.Equal(t, []string{"request 1"}, f.room.lines())
}

func TestControlQueue_TheLineOfAHigherProjectGoesFirst(t *testing.T) {
	f := newQueueFixture()
	f.room.set("active")
	ctx := context.Background()
	require.NoError(t, f.queue.Send(ctx, "blog", "blog request"))
	require.NoError(t, f.queue.Send(ctx, "shop", "shop request"))
	require.NoError(t, f.queue.Send(ctx, "game", "game request"))
	require.Empty(t, f.room.lines(), "a busy control room gets no line")

	f.room.set("completed")
	f.later(time.Second)
	f.room.set("active")
	f.later(controlSettleForTest)
	f.room.set("completed")
	f.later(time.Second)
	f.later(controlSettleForTest)

	require.Equal(t, []string{"game request", "blog request", "shop request"}, f.room.lines())
}

func TestControlQueue_ANewLineWaitsUntilTheTypedOneSettles(t *testing.T) {
	f := newQueueFixture()
	ctx := context.Background()
	require.NoError(t, f.queue.Send(ctx, "blog", "first"))

	require.NoError(t, f.queue.Send(ctx, "game", "second"))
	require.Equal(t, []string{"first"}, f.room.lines())

	f.later(controlSettleForTest)
	require.Equal(t, []string{"first", "second"}, f.room.lines())
}

func TestControlQueue_ThePriorityIsReadWhenTheLineIsPicked(t *testing.T) {
	f := newQueueFixture()
	f.room.set("active")
	ctx := context.Background()
	require.NoError(t, f.queue.Send(ctx, "game", "game request"))
	require.NoError(t, f.queue.Send(ctx, "blog", "blog request"))

	f.projects["blog"] = domain.ProjectHighest
	f.projects["game"] = domain.ProjectLow
	f.room.set("completed")
	f.later(time.Second)

	require.Equal(t, []string{"blog request"}, f.room.lines())
}

func TestControlQueue_ALineThatWaitedTooLongIsTypedIntoABusyControlRoom(t *testing.T) {
	f := newQueueFixture()
	f.room.set("active")
	require.NoError(t, f.queue.Send(context.Background(), "blog", "request"))

	f.later(time.Minute)
	require.Empty(t, f.room.lines())
	f.later(time.Minute)

	require.Equal(t, []string{"request"}, f.room.lines())
}

func TestControlQueue_NoControlRoomRefusesTheLine(t *testing.T) {
	f := newQueueFixture()
	f.room.missing = true

	require.Error(t, f.queue.Send(context.Background(), "blog", "request"))
}

// controlSettleForTest is the settle time of the control queue: a typed line keeps the next one back this long.
const controlSettleForTest = 10 * time.Second
