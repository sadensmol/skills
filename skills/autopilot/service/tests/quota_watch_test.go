package tests

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/antigravity"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	quotaRule   = "────────────────────────────────────────────────────────────"
	quotaFooter = "Main · Gemini 4 Neon · 45% · high · 5h 0% left ↻ 23:29 · wk 48% left ↻ Thu 13:29 · cpu 7% gpu 0% mem 38% disk 82%"
)

func agyQuotaScreen(errLine, draft, footer string) string {
	return fmt.Sprintf("%s\n> autopilot inbox wait\n\n  %s\n\n%s\n>%s\n%s\n%s\n", quotaRule, errLine, quotaRule, draft, quotaRule, footer)
}

type quotaRuns struct {
	runs []domain.Run
}

func (r *quotaRuns) ListActive(context.Context) ([]domain.Run, error) {
	return append([]domain.Run(nil), r.runs...), nil
}

type quotaSessions struct {
	mu       sync.Mutex
	control  string
	harness  map[string]string
	screens  map[string]string
	sequence map[string][]string
}

func (s *quotaSessions) SessionByName(_ context.Context, _, name string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.control == "" || name != "auto main" {
		return "", agterm.ErrNoSession
	}
	return s.control, nil
}

func (s *quotaSessions) Realized(_ context.Context, sessionID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.harness[sessionID]
	if !ok {
		return false, agterm.ErrNoSession
	}
	return true, nil
}

func (s *quotaSessions) Harness(_ context.Context, sessionID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.harness[sessionID]
	if !ok {
		return "", agterm.ErrNoSession
	}
	return h, nil
}

func (s *quotaSessions) Text(_ context.Context, sessionID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq := s.sequence[sessionID]; len(seq) > 0 {
		next := seq[0]
		s.sequence[sessionID] = seq[1:]
		return next, nil
	}
	return s.screens[sessionID], nil
}

type recordedWaker struct {
	mu       sync.Mutex
	messages map[domain.IssueKey][]string
}

func (w *recordedWaker) Deliver(_ context.Context, key domain.IssueKey, line string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.messages == nil {
		w.messages = map[domain.IssueKey][]string{}
	}
	w.messages[key] = append(w.messages[key], line)
	return nil
}

func (w *recordedWaker) got(key domain.IssueKey) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.messages[key]...)
}

func (w *recordedWaker) keys() []domain.IssueKey {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]domain.IssueKey, 0, len(w.messages))
	for k := range w.messages {
		out = append(out, k)
	}
	return out
}

// fails when exhausted quota still types wake lines into 429-stopped agy sessions.
func TestQuotaGate_ExhaustedQuotaSuppressesPrematureWakeTyping(t *testing.T) {
	now := time.Now().UTC()
	ready := false
	checks := 0
	gate := func(context.Context, usecase.QuotaStop) (bool, error) {
		checks++
		return ready, nil
	}

	ctrlRoom := &queuedRoom{status: "completed", screen: agyQuotaScreen("Error: individual quota reached", "", quotaFooter)}
	queue := usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: "acme",
		Sessions:        ctrlRoom,
		Projects:        priorities{"blog": domain.ProjectNormal},
		QuotaReady:      gate,
		Tick:            time.Second,
		Now:             func() time.Time { return now },
	})
	require.NoError(t, queue.Send(t.Context(), "blog", "pending request"))

	run := domain.Run{IssueKey: inboxRunKey, SessionID: "sess-5", WorktreeBase: t.TempDir(), Phase: "implementing", Harness: domain.HarnessAntigravity}
	rRoom := &runRoom{harness: domain.HarnessAntigravity, screen: agyQuotaScreen("Error: model quota reached", "", quotaFooter)}
	inbox := usecase.NewRunInbox(usecase.RunInboxData{
		Runs:       inboxRuns{run: run},
		Sessions:   rRoom,
		QuotaReady: gate,
		Tick:       time.Second,
		Now:        func() time.Time { return now },
	})
	require.NoError(t, inbox.Put(run, "pending run line"))

	now = now.Add(2 * time.Minute)
	queue.Pump(t.Context())
	inbox.Pump(t.Context())
	require.Empty(t, ctrlRoom.lines(), "exhausted quota must suppress control wake line")
	require.Empty(t, rRoom.lines(), "exhausted quota must suppress run wake line")
	require.Equal(t, 2, checks)

	ready = true
	queue.Pump(t.Context())
	inbox.Pump(t.Context())
	require.Len(t, ctrlRoom.lines(), 1)
	require.Len(t, rRoom.lines(), 1)
	require.Equal(t, 4, checks)

	idleRoom := &queuedRoom{status: "completed", screen: agyQuotaScreen("done", "", quotaFooter)}
	idleQueue := usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: "acme",
		Sessions:        idleRoom,
		Projects:        priorities{},
		QuotaReady:      gate,
		Tick:            time.Second,
		Now:             func() time.Time { return now },
	})
	require.NoError(t, idleQueue.Send(t.Context(), "", "normal message"))
	now = now.Add(2 * time.Minute)
	idleQueue.Pump(t.Context())
	require.Len(t, idleRoom.lines(), 1)
	require.Equal(t, 4, checks, "QuotaReady must not be called when screen is not quota-exhausted")
}

// fails when QuotaWatch probes usage for non-Antigravity sessions.
func TestQuotaWatch_NoOpWhenNotAntigravity(t *testing.T) {
	usageCalls := 0
	sessions := &quotaSessions{
		control: "ctrl",
		harness: map[string]string{"ctrl": domain.HarnessClaude, "sess-1": domain.HarnessOpenCode},
		screens: map[string]string{"ctrl": screenWithInput(""), "sess-1": screenWithInput("")},
	}
	waker := &recordedWaker{}
	watch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		AgtermWorkspace: "acme",
		Runs:            &quotaRuns{runs: []domain.Run{{IssueKey: "ACM-1", SessionID: "sess-1", Phase: "implementing", Harness: domain.HarnessOpenCode}}},
		Sessions:        sessions,
		Waker:           waker,
		Usage: func(context.Context) (antigravity.Quota, error) {
			usageCalls++
			return antigravity.Quota{}, nil
		},
		Now: time.Now,
	})

	require.NoError(t, watch.Tick(t.Context()))
	require.Zero(t, usageCalls)
	require.Empty(t, waker.keys())
}

// fails when QuotaWatch wakes before ResetAt+10s, misses control/child runs after reset, wakes skipped runs/drafts, or double-nudges the same fingerprint.
func TestQuotaWatch_WaitsForResetAndWakesControlAndActiveRuns(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	resetAt := now.Add(2 * time.Hour)
	exhausted := agyQuotaScreen("Error: Individual quota reached (code 429)", "", quotaFooter)
	exhaustedNewCPU := agyQuotaScreen("Error: Individual quota reached (code 429)", "", "Main · Gemini 4 Neon · 45% · high · 5h 100% left · cpu 24% gpu 0% mem 41% disk 82%")
	draftScreen := agyQuotaScreen("Error: Individual quota reached (code 429)", " hold on", quotaFooter)

	sessions := &quotaSessions{
		control: "ctrl",
		harness: map[string]string{
			"ctrl":   domain.HarnessAntigravity,
			"sess-1": domain.HarnessAntigravity,
			"sess-2": domain.HarnessAntigravity,
			"sess-3": domain.HarnessAntigravity,
			"sess-4": domain.HarnessAntigravity,
			"sess-5": domain.HarnessAntigravity,
			"sess-6": domain.HarnessAntigravity,
			"sess-7": domain.HarnessAntigravity,
		},
		screens: map[string]string{
			"ctrl":   exhausted,
			"sess-1": exhausted,
			"sess-2": exhausted,
			"sess-3": exhausted,
			"sess-4": exhausted,
			"sess-5": exhausted,
			"sess-6": draftScreen,
			"sess-7": exhausted,
		},
	}
	runs := &quotaRuns{runs: []domain.Run{
		{IssueKey: "ACM-1", SessionID: "sess-1", Phase: "implementing", Harness: domain.HarnessAntigravity},
		{IssueKey: "ACM-2", SessionID: "sess-2", Phase: "qa", Harness: domain.HarnessAntigravity},
		{IssueKey: "ACM-3", SessionID: "sess-3", Phase: "pr", Harness: domain.HarnessAntigravity},
		{IssueKey: "ACM-4", SessionID: "sess-4", Phase: "blocked", Harness: domain.HarnessAntigravity},
		{IssueKey: "ACM-5", SessionID: "sess-5", Phase: "implementing", Pause: domain.PauseLane, Harness: domain.HarnessAntigravity},
		{IssueKey: "ACM-6", SessionID: "sess-6", Phase: "implementing", Harness: domain.HarnessAntigravity},
		{IssueKey: "ACM-7", SessionID: "sess-7", Phase: "implementing", Harness: domain.HarnessAntigravity},
	}}

	ctrlRoom := &queuedRoom{status: "completed", screen: exhausted}
	controlQueue := usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: "acme",
		Sessions:        ctrlRoom,
		Projects:        priorities{"blog": domain.ProjectNormal},
		Tick:            time.Second,
		Now:             func() time.Time { return now },
	})
	waker := &recordedWaker{}
	usageCalls := 0
	remaining := 0.0
	watch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		AgtermWorkspace: "acme",
		Runs:            runs,
		Sessions:        sessions,
		Control:         controlQueue,
		Waker:           waker,
		Usage: func(context.Context) (antigravity.Quota, error) {
			usageCalls++
			return antigravity.Quota{Buckets: []antigravity.Bucket{
				{ID: "gemini-5h", Window: "5h", RemainingFraction: remaining, ResetAt: resetAt},
				{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.48, ResetAt: resetAt.Add(24 * time.Hour)},
			}}, nil
		},
		Now: func() time.Time { return now },
	})

	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, 1, usageCalls, "one usage probe per tick")
	require.Empty(t, waker.keys())

	now = resetAt.Add(5 * time.Second)
	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, 1, usageCalls, "cached until ResetAt + 10s")
	ready, err := watch.Ready(t.Context(), usecase.QuotaStop{SessionID: "sess-1", Limit: agterm.QuotaAntigravity, Model: "gemini-4-neon-high"})
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, 1, usageCalls)
	require.Empty(t, waker.keys())

	now = resetAt.Add(10 * time.Second)
	remaining = 1.0
	// sess-7 acquires a user draft between initial scan and immediate pre-wake re-verification
	sessions.screens["sess-7"] = draftScreen
	sessions.sequence = map[string][]string{"sess-7": {exhausted}}

	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, 2, usageCalls)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	line, err := controlQueue.Take(ctx)
	cancel()
	require.NoError(t, err)
	require.Equal(t, "autopilot quota reset: resume interrupted work, continue any interrupted subagents by their existing IDs, and audit all active runs", line)

	require.Equal(t, []string{"autopilot quota reset ACM-1: continue the run; continue any interrupted subagent by its existing ID and check pending work"}, waker.got("ACM-1"))
	require.Equal(t, []string{"autopilot quota reset ACM-2: continue the run; continue any interrupted subagent by its existing ID and check pending work"}, waker.got("ACM-2"))
	require.Empty(t, waker.got("ACM-3"), "pr phase must be skipped")
	require.Empty(t, waker.got("ACM-4"), "blocked phase must be skipped")
	require.Empty(t, waker.got("ACM-5"), "paused run must be skipped")
	require.Empty(t, waker.got("ACM-6"), "run with user draft must be skipped")
	require.Empty(t, waker.got("ACM-7"), "run that acquired a draft before wake must be skipped")

	// footer device stats changing must not alter the last-turn fingerprint or bypass the 5m cooldown
	sessions.screens["ctrl"] = exhaustedNewCPU
	sessions.screens["sess-1"] = exhaustedNewCPU
	sessions.screens["sess-2"] = exhaustedNewCPU
	now = now.Add(time.Minute)
	require.NoError(t, watch.Tick(t.Context()))
	require.Len(t, waker.got("ACM-1"), 1, "must not double-nudge within 5m cooldown")
	require.Len(t, waker.got("ACM-2"), 1, "must not double-nudge within 5m cooldown")

	ctx2, cancel2 := context.WithTimeout(t.Context(), 30*time.Millisecond)
	_, err = controlQueue.Take(ctx2)
	cancel2()
	require.ErrorIs(t, err, context.DeadlineExceeded, "control room must not be double-nudged within 5m cooldown")
}

// fails when exhausted quota with zero ResetAt does not re-check after one minute.
func TestQuotaWatch_ZeroResetTimeRechecksEveryMinute(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	exhausted := agyQuotaScreen("Error: RESOURCE_EXHAUSTED", "", quotaFooter)
	sessions := &quotaSessions{
		control: "ctrl",
		harness: map[string]string{"ctrl": domain.HarnessAntigravity},
		screens: map[string]string{"ctrl": exhausted},
	}
	ctrlRoom := &queuedRoom{status: "completed", screen: exhausted}
	controlQueue := usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: "acme",
		Sessions:        ctrlRoom,
		Projects:        priorities{},
		Tick:            time.Second,
		Now:             func() time.Time { return now },
	})
	usageCalls := 0
	remaining := 0.0
	watch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		AgtermWorkspace: "acme",
		Runs:            &quotaRuns{},
		Sessions:        sessions,
		Control:         controlQueue,
		Waker:           &recordedWaker{},
		Usage: func(context.Context) (antigravity.Quota, error) {
			usageCalls++
			return antigravity.Quota{Buckets: []antigravity.Bucket{
				{ID: "gemini-5h", Window: "5h", RemainingFraction: remaining},
			}}, nil
		},
		Now: func() time.Time { return now },
	})

	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, 1, usageCalls)

	now = now.Add(30 * time.Second)
	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, 1, usageCalls, "must cache for 1m when ResetAt is zero")

	now = now.Add(30 * time.Second)
	remaining = 0.5
	require.NoError(t, watch.Tick(t.Context()))
	require.Equal(t, 2, usageCalls)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	line, err := controlQueue.Take(ctx)
	cancel()
	require.NoError(t, err)
	require.Contains(t, line, "autopilot quota reset:")
}

func openCodeStopScreen(t *testing.T, lastTurn string) string {
	t.Helper()
	return strings.Replace(recordedScreen(t, "idle.txt"), openCodeRecordedReply, lastTurn, 1)
}

func openCodeStoppedRun(t *testing.T, watch *usecase.QuotaWatch, screen string, now *time.Time) (*usecase.RunInbox, *runRoom) {
	t.Helper()
	run := domain.Run{IssueKey: inboxRunKey, SessionID: "sess-5", WorktreeBase: t.TempDir(), Phase: "implementing", Harness: domain.HarnessOpenCode}
	room := &runRoom{harness: domain.HarnessOpenCode, screen: screen}
	inbox := usecase.NewRunInbox(usecase.RunInboxData{
		Runs:       inboxRuns{run: run},
		Sessions:   room,
		QuotaReady: watch.Ready,
		Tick:       time.Second,
		Now:        func() time.Time { return *now },
	})
	require.NoError(t, inbox.Put(run, "pending run line"))
	return inbox, room
}

// fails when a wake line reaches an OpenCode session stopped on the OpenAI usage limit before its estimated reset.
func TestQuotaWatch_OpenCodeUsageLimitHoldsWakeUntilEstimatedReset(t *testing.T) {
	now := time.Date(2031, 3, 18, 9, 0, 0, 0, time.UTC)
	resetAt := now.Add(3 * time.Hour)
	resetReads := 0
	watch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		OpenAIReset: func(context.Context) (time.Time, error) {
			resetReads++
			return resetAt, nil
		},
		Now: func() time.Time { return now },
	})
	inbox, room := openCodeStoppedRun(t, watch, openCodeStopScreen(t, openCodeOpenAIUsageError), &now)

	for _, at := range []time.Time{now.Add(2 * time.Minute), resetAt.Add(-time.Minute)} {
		now = at
		inbox.Pump(t.Context())
	}
	require.Empty(t, room.lines())

	now = resetAt.Add(time.Minute)
	inbox.Pump(t.Context())
	inbox.Pump(t.Context())
	require.Len(t, room.lines(), 1)
	require.Equal(t, 1, resetReads)
}

// fails when an unreadable OpenAI reset does not hold the wake line for one hour.
func TestQuotaWatch_OpenCodeUnreadableResetHoldsOneHour(t *testing.T) {
	now := time.Date(2031, 3, 18, 9, 0, 0, 0, time.UTC)
	watch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		OpenAIReset: func(context.Context) (time.Time, error) { return time.Time{}, errors.New("no ChatGPT sign-in") },
		Now:         func() time.Time { return now },
	})
	inbox, room := openCodeStoppedRun(t, watch, openCodeStopScreen(t, openCodeOpenAIUsageError), &now)
	now = now.Add(2 * time.Minute)
	stoppedAt := now

	inbox.Pump(t.Context())
	now = stoppedAt.Add(59 * time.Minute)
	inbox.Pump(t.Context())
	require.Empty(t, room.lines())

	now = stoppedAt.Add(61 * time.Minute)
	inbox.Pump(t.Context())
	require.Len(t, room.lines(), 1)
}

// fails when the monthly allowance alert does not give the reset in the owner's timezone.
func TestQuotaWatch_MonthlyAlertTimeIsInTheOwnersTimezone(t *testing.T) {
	now := time.Date(2031, 3, 18, 9, 0, 0, 0, time.UTC)
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	var alerts []string
	watch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		Alert:    func(_ context.Context, text string) error { alerts = append(alerts, text); return nil },
		Location: berlin,
		Now:      func() time.Time { return now },
	})
	inbox, _ := openCodeStoppedRun(t, watch, openCodeStopScreen(t, openCodeGoogleMonthlyError), &now)

	inbox.Pump(t.Context())

	require.Len(t, alerts, 1)
	require.Contains(t, alerts[0], "2031-04-01 02:00 CEST")
}

// fails when the monthly Google allowance does not hold the control room and runs until the next month, or alerts
// the owner more than once.
func TestQuotaWatch_OpenCodeMonthlyAllowanceHoldsUntilNextMonthAndAlertsOnce(t *testing.T) {
	now := time.Date(2031, 3, 18, 9, 0, 0, 0, time.UTC)
	var alerts []string
	watch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		Alert: func(_ context.Context, text string) error {
			alerts = append(alerts, text)
			return nil
		},
		Now: func() time.Time { return now },
	})
	stopped := openCodeStopScreen(t, openCodeGoogleMonthlyError)
	ctrlRoom := &queuedRoom{status: "completed", screen: stopped}
	queue := usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: "acme",
		Sessions:        ctrlRoom,
		Projects:        priorities{"blog": domain.ProjectNormal},
		QuotaReady:      watch.Ready,
		Tick:            time.Second,
		Now:             func() time.Time { return now },
	})
	require.NoError(t, queue.Send(t.Context(), "blog", "pending request"))
	inbox, room := openCodeStoppedRun(t, watch, stopped, &now)

	for _, at := range []time.Time{now.Add(2 * time.Minute), time.Date(2031, 3, 31, 23, 59, 0, 0, time.UTC)} {
		now = at
		queue.Pump(t.Context())
		inbox.Pump(t.Context())
	}
	require.Empty(t, ctrlRoom.lines())
	require.Empty(t, room.lines())
	require.Len(t, alerts, 1)
	require.Contains(t, alerts[0], "Google AI")
	require.Contains(t, alerts[0], "2031-04-01 00:00 UTC")

	now = time.Date(2031, 4, 1, 0, 1, 0, 0, time.UTC)
	queue.Pump(t.Context())
	inbox.Pump(t.Context())
	require.Len(t, ctrlRoom.lines(), 1)
	require.Len(t, room.lines(), 1)
	require.Len(t, alerts, 1)
}
