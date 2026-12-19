package tests

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	claudeIdle = "a reply\n─────────\n❯ \n─────────\n  ⏵⏵ auto mode on · 1 shell"
	claudeBusy = "a reply\n─────────\n❯ \n─────────\n  ⏵⏵ auto mode on · esc to interrupt"
)

type trimFixture struct {
	*queueFixture
	tokens   int
	agyReads int
}

// newTrimFixture is a control room whose waiter waits with no line, on this screen.
func newTrimFixture(t *testing.T, screen string) *trimFixture {
	f := &trimFixture{queueFixture: newQueueFixture(), tokens: 150_000}
	f.room.show(screen)
	f.queue = usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: "acme",
		Sessions:        f.room,
		Projects:        f.projects,
		ClaudeTokens:    func(string) (int, error) { return f.tokens, nil },
		AntigravityTokens: func(string) (int, error) {
			f.agyReads++
			return f.tokens, nil
		},
		Tick: time.Second,
		Now:  func() time.Time { return f.now },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _ = f.queue.Take(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	// the waiter attaches in its own goroutine
	require.Eventually(t, func() bool {
		f.quiet(0)
		f.quiet(6 * time.Minute)
		return len(f.room.lines()) > 0
	}, time.Second, time.Millisecond)
	return f
}

func (f *trimFixture) quiet(d time.Duration) {
	f.now = f.now.Add(d)
	f.queue.Trim(context.Background())
}

func TestControlTrim_AnIdleLargeControlRoomIsCompactedOnce(t *testing.T) {
	f := newTrimFixture(t, claudeIdle)

	f.quiet(9 * time.Minute)

	require.Len(t, f.room.lines(), 1)
	require.True(t, strings.HasPrefix(f.room.lines()[0], "/compact Keep only what is still open"))
}

func TestControlTrim_OpenCodeReadsTheSizeOnItsScreen(t *testing.T) {
	f := newTrimFixture(t, strings.Replace(recordedScreen(t, "idle.txt"), "28.1K (3%)", "120.5K (60%)", 1))

	require.Equal(t, []string{"/compact"}, f.room.lines())
}

func TestControlTrim_OpenCodeWaitsForAQueuedCompaction(t *testing.T) {
	large := func(name string) string {
		return strings.Replace(recordedScreen(t, name), "28.1K (3%)", "120.5K (60%)", 1)
	}
	f := newTrimFixture(t, large("idle.txt"))
	f.room.show(large("compact-queued.txt"))

	f.quiet(31 * time.Minute)
	f.quiet(6 * time.Minute)

	require.Len(t, f.room.lines(), 1, "only the compaction before it was queued")
}

func TestControlTrim_LaterItCompactsAgainOnceTheContextGrew(t *testing.T) {
	f := newTrimFixture(t, claudeIdle)
	f.tokens = 70_000
	f.quiet(11 * time.Minute) // the first read after the compaction is its base

	f.tokens = 100_000
	f.quiet(11 * time.Minute)

	require.Len(t, f.room.lines(), 2)
}

func TestControlTrim_TheReloadAfterACompactionDoesNotCompactAgain(t *testing.T) {
	f := newTrimFixture(t, claudeIdle)
	f.tokens = 80_000

	for range 6 {
		f.quiet(11 * time.Minute)
	}

	require.Len(t, f.room.lines(), 1, "a context that did not grow by trimGrowth is not compacted again")
}

func TestControlTrim_AMidSizeContextIsCompacted(t *testing.T) {
	f := newTrimFixture(t, claudeIdle)
	f.tokens = 70_000
	f.quiet(11 * time.Minute)

	f.tokens = 101_000
	f.quiet(11 * time.Minute)

	require.Len(t, f.room.lines(), 2)
}

func TestControlTrim_IsHeld(t *testing.T) {
	for name, change := range map[string]func(f *trimFixture){
		"by a running turn":         func(f *trimFixture) { f.room.show(claudeBusy) },
		"by the agent status":       func(f *trimFixture) { f.room.set("active") },
		"by the owner's draft":      func(f *trimFixture) { f.room.show(strings.Replace(claudeIdle, "❯ ", "❯ wait", 1)) },
		"by a small context":        func(f *trimFixture) { f.tokens = 20_000 },
		"by a dialog on the screen": func(f *trimFixture) { f.room.show("Do you want to proceed?") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTrimFixture(t, claudeIdle)
			change(f)

			f.quiet(31 * time.Minute)
			f.quiet(6 * time.Minute)

			require.Len(t, f.room.lines(), 1, "only the compaction before the change")
		})
	}
}

func TestControlTrim_NoWaiterMeansALineIsInWork(t *testing.T) {
	f := newQueueFixture()
	f.room.show(claudeIdle)

	f.queue.Trim(context.Background())
	f.now = f.now.Add(time.Hour)
	f.queue.Trim(context.Background())

	require.Empty(t, f.room.lines())
}

func TestControlTrim_AntigravityCompactsWithItsOwnSize(t *testing.T) {
	agyIdle := "a reply\n─────────\n> \n─────────\n? for shortcuts        auto · Gemini 4 Neon · high"
	f := newTrimFixture(t, agyIdle)

	require.Equal(t, []string{"/compact"}, f.room.lines())
	require.Positive(t, f.agyReads)
}
