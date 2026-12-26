package tests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/agterm"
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
	screens []string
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
	if len(r.screens) > 0 {
		screen := r.screens[0]
		r.screens = r.screens[1:]
		return screen, nil
	}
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

func TestRunInbox_NativeResumeWithoutAWaiterWakesOnceAndConsumesPendingLines(t *testing.T) {
	t.Parallel()
	for _, harness := range []string{"claude", "opencode"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			f := newRunInboxFixture(t)
			f.room.harness = harness
			if harness == "opencode" {
				f.room.screen = nativeFooterScreen("", compactOpenCodeFooter)
			}
			const restart = "autopilot restarted ACM-5: continue the run"
			const tell = "control room: continue from the saved command"
			require.NoError(t, f.inbox.Put(f.run, restart))
			require.NoError(t, f.inbox.Put(f.run, tell))
			f.now = f.now.Add(2 * time.Minute)

			f.inbox.Pump(t.Context())
			f.inbox.Pump(t.Context())

			require.Len(t, f.room.lines(), 1)
			require.Contains(t, f.room.lines()[0], "autopilot inbox wait --run ACM-5")
			require.Equal(t, []string{restart, tell}, inboxLines(t, f.run.WorktreeBase))
			lines, err := f.inbox.Take(t.Context(), inboxRunKey)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("%s\n%s", restart, tell), lines)
			require.Empty(t, inboxLines(t, f.run.WorktreeBase))
			f.now = f.now.Add(10 * time.Minute)
			f.inbox.Pump(t.Context())
			require.Len(t, f.room.lines(), 1)
		})
	}
}

func TestRunInbox_NativeWakeRefusesUnsafeScreensIncludingTheFinalRead(t *testing.T) {
	t.Parallel()
	for _, harness := range []string{"claude", "opencode"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			empty := fmt.Sprintf("bypass permissions on\n%s", screenWithInput(""))
			draft := fmt.Sprintf("bypass permissions on\n%s", screenWithInput("keep my draft\nand this line"))
			if harness == "opencode" {
				empty = nativeFooterScreen("", compactOpenCodeFooter)
				draft = nativeFooterScreen("Main auto · Atlas-3\nbuild-node\ncpu7% mem41%", compactOpenCodeFooter)
			}
			for _, unsafe := range []string{draft, "starting", fmt.Sprintf("%s\n%s", empty, commandDialog), fmt.Sprintf("%s\n%s", empty, trustDialog), fmt.Sprintf("%s\n%s", empty, bypassDialog), fmt.Sprintf("%s\nesc interrupt", empty), fmt.Sprintf("%s\nesc to interrupt", empty)} {
				for _, finalRead := range []bool{false, true} {
					f := newRunInboxFixture(t)
					f.room.harness = harness
					f.room.screen = unsafe
					if finalRead {
						f.room.screens = []string{empty}
					}
					require.NoError(t, f.inbox.Put(f.run, "pending message"))
					f.now = f.now.Add(2 * time.Minute)

					f.inbox.Pump(t.Context())

					require.Empty(t, f.room.lines(), "harness=%s finalRead=%t screen=%s", harness, finalRead, unsafe)
					require.Equal(t, []string{"pending message"}, inboxLines(t, f.run.WorktreeBase))
				}
			}
		})
	}
}

func TestRunInbox_RemoteLivePaneStateWakesTheExistingNativeSession(t *testing.T) {
	for _, harness := range []string{"claude", "opencode"} {
		t.Run(harness, func(t *testing.T) {
			f := newRunInboxFixture(t)
			fake := t.TempDir()
			t.Setenv("FAKE_AGTERM_DIR", fake)
			tree := fmt.Sprintf(`{"ok":true,"result":{"tree":{"workspaces":[{"sessions":[{"id":"sess-5","realized":false,"status":"completed","foreground":[%q,"--session","saved-session"],"surfaces":[{"paneID":"pane-5"}]}]}]}}}`, harness)
			require.NoError(t, os.WriteFile(filepath.Join(fake, "tree.json"), []byte(tree), 0o600))
			screen := f.room.screen
			if harness == "opencode" {
				screen = nativeFooterScreen("", compactOpenCodeFooter)
			}
			require.NoError(t, os.WriteFile(filepath.Join(fake, "text.txt"), []byte(screen), 0o600))
			bin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
			require.NoError(t, err)
			client := agterm.New(bin, "/unused/test.sock")
			state, err := client.State(t.Context(), f.run.SessionID)
			require.NoError(t, err)
			require.True(t, state.Realized)
			require.Equal(t, "completed", state.Status)
			require.Equal(t, []string{harness, "--session", "saved-session"}, state.Foreground)
			f.inbox = usecase.NewRunInbox(usecase.RunInboxData{Runs: inboxRuns{run: f.run}, Sessions: client, Now: func() time.Time { return f.now }})
			require.NoError(t, f.inbox.Put(f.run, "pending resume"))
			f.now = f.now.Add(2 * time.Minute)

			f.inbox.Pump(t.Context())
			f.inbox.Pump(t.Context())

			calls, err := os.ReadFile(filepath.Join(fake, "argv.log"))
			require.NoError(t, err)
			require.Equal(t, 2, strings.Count(string(calls), "session\ttype\t"))
			require.Contains(t, string(calls), "autopilot inbox wait --run ACM-5")
			lines, err := f.inbox.Take(t.Context(), inboxRunKey)
			require.NoError(t, err)
			require.Equal(t, "pending resume", lines)
			require.Empty(t, inboxLines(t, f.run.WorktreeBase))
		})
	}
}

type inboxAdmission struct {
	run domain.Run
	keys []domain.IssueKey
}

func (a *inboxAdmission) FindByKey(_ context.Context, key domain.IssueKey) (domain.Run, error) {
	if key != a.run.IssueKey { return domain.Run{}, domain.ErrNotFound }
	return a.run, nil
}

func (a *inboxAdmission) SetPauseHit(_ context.Context, key domain.IssueKey, _ time.Time) error {
	if key != a.run.IssueKey { return domain.ErrNotFound }
	a.run.PauseHit = true
	return nil
}

func (a *inboxAdmission) Enter(_ context.Context, key domain.IssueKey) (func(), error) {
	if key != a.run.IssueKey { return nil, domain.ErrNotFound }
	a.keys = append(a.keys, key)
	return nil, usecase.ErrLaneBusy
}

func TestRunInbox_RestoredStepBootstrapsSameCoordinatorWithoutQAAdmission(t *testing.T) {
	for _, harness := range []string{"claude", "opencode"} {
		t.Run(harness, func(t *testing.T) {
			f := newRunInboxFixture(t)
			f.run.Phase, f.run.Pause = "qa", domain.PauseStep
			before := f.run
			fake := t.TempDir()
			t.Setenv("FAKE_AGTERM_DIR", fake)
			tree := fmt.Sprintf(`{"ok":true,"result":{"tree":{"workspaces":[{"sessions":[{"id":"sess-5","realized":false,"foreground":[%q,"--session","saved-coordinator"],"surfaces":[{"paneID":"same-pane"}]}]}]}}}`, harness)
			require.NoError(t, os.WriteFile(filepath.Join(fake, "tree.json"), []byte(tree), 0o600))
			screen := f.room.screen
			if harness == "opencode" { screen = nativeFooterScreen("", compactOpenCodeFooter) }
			require.NoError(t, os.WriteFile(filepath.Join(fake, "text.txt"), []byte(screen), 0o600))
			bin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
			require.NoError(t, err)
			client := agterm.New(bin, "/unused/test.sock")
			f.inbox = usecase.NewRunInbox(usecase.RunInboxData{Runs:inboxRuns{run:f.run}, Sessions:client, Now:func() time.Time { return f.now }})
			const resumed = "autopilot resumed ACM-5: continue the run"
			const released = "control room: resume the same QA checkpoint after normal admission; keep the exact saved command"
			require.NoError(t, f.inbox.Put(f.run, resumed))
			require.NoError(t, f.inbox.Put(f.run, released))
			f.now = f.now.Add(2*time.Minute)

			f.inbox.Pump(t.Context())
			f.inbox.Pump(t.Context())

			calls, err := os.ReadFile(filepath.Join(fake, "argv.log"))
			if !os.IsNotExist(err) { require.NoError(t, err) }
			require.Equal(t, 2, strings.Count(string(calls), "session\ttype\t"))
			require.Contains(t, string(calls), "--target\tsess-5\tautopilot inbox ACM-5:")
			require.Contains(t, string(calls), "`autopilot inbox wait --run ACM-5`")
			require.NotContains(t, string(calls), "session\tnew")
			require.Equal(t, []string{resumed,released}, inboxLines(t, f.run.WorktreeBase))
			handler := socket.NewInboxHandler(nil, f.inbox)
			response := handler(t.Context(), socket.Request{Verb:socket.VerbInbox, Key:string(inboxRunKey)})
			require.Equal(t, socket.CodeOK, response.Code)
			require.Equal(t, fmt.Sprintf("%s\n%s", resumed,released), response.Output)
			require.Empty(t, inboxLines(t, f.run.WorktreeBase))
			require.Equal(t, before, f.run)
			admission := &inboxAdmission{run:f.run}
			executed := false
			guarded := socket.QALane(admission, socket.NewSteps(), admission, nil, func() time.Time { return f.now }, func(context.Context,socket.Request) socket.Response {
				executed = true
				return socket.Response{}
			})
			response = guarded(t.Context(), socket.Request{Verb:socket.VerbGate,Key:string(inboxRunKey)})
			require.Equal(t, socket.CodePaused, response.Code)
			require.False(t, executed)
			require.Equal(t, []domain.IssueKey{inboxRunKey}, admission.keys)
			require.Equal(t, before, admission.run)
		})
	}
}

func TestRunInbox_StepBootstrapKeepsProtectedPausesAndUnsafeScreens(t *testing.T) {
	t.Parallel()
	for _, harness := range []string{"claude", "opencode"} {
		for _, pause := range []domain.Pause{domain.PauseStep,domain.PauseFrozen,domain.PauseParked,domain.PauseTest,domain.PauseLane,domain.Pause("unknown")} {
			t.Run(fmt.Sprintf("%s/%s",harness,pause), func(t *testing.T) {
				t.Parallel()
				f := newRunInboxFixture(t)
				f.run.Pause = pause
				f.room.harness = harness
				empty := f.room.screen
				draft := fmt.Sprintf("bypass permissions on\n%s",screenWithInput("owner draft"))
				if harness == "opencode" {
					empty = nativeFooterScreen("",compactOpenCodeFooter)
					draft = nativeFooterScreen("owner draft",compactOpenCodeFooter)
				}
				f.room.screen = empty
				f.inbox = usecase.NewRunInbox(usecase.RunInboxData{Runs:inboxRuns{run:f.run},Sessions:f.room,Now:func() time.Time { return f.now }})
				require.NoError(t, f.inbox.Put(f.run, "pending control-plane handoff"))
				f.now = f.now.Add(2*time.Minute)
				if pause != domain.PauseStep {
					f.inbox.Pump(t.Context())
				} else {
					for _, unsafe := range []string{draft,"starting",fmt.Sprintf("%s\nesc to interrupt",empty),fmt.Sprintf("%s\n%s",empty,commandDialog),fmt.Sprintf("%s\n%s",empty,trustDialog),fmt.Sprintf("%s\n%s",empty,bypassDialog)} {
						for _, finalRead := range []bool{false,true} {
							f.room.screen = unsafe
							if finalRead { f.room.screens = []string{empty} }
							f.inbox.Pump(t.Context())
							f.room.screens = nil
						}
					}
				}
				require.Empty(t, f.room.lines())
				require.Equal(t, []string{"pending control-plane handoff"}, inboxLines(t,f.run.WorktreeBase))
			})
		}
	}
}

func TestRunInbox_StepBootstrapDoesNotDuplicateAnAttachedWaiter(t *testing.T) {
	t.Parallel()
	for _, harness := range []string{"claude", "opencode"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			f := newRunInboxFixture(t)
			f.run.Pause = domain.PauseStep
			f.room.harness = harness
			if harness == "opencode" { f.room.screen = nativeFooterScreen("",compactOpenCodeFooter) }
			f.inbox = usecase.NewRunInbox(usecase.RunInboxData{Runs:inboxRuns{run:f.run},Sessions:f.room,Now:func() time.Time { return f.now }})
			require.NoError(t, f.inbox.Put(f.run, ""))
			f.now = f.now.Add(2*time.Minute)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			type answer struct { text string; err error }
			delivered := make(chan answer,1)
			go func() { text, err := f.inbox.Take(ctx,inboxRunKey); delivered <- answer{text:text,err:err} }()
			path := filepath.Join(f.run.WorktreeBase,"run","inbox.md")
			require.Eventually(t,func() bool { _, err := os.Stat(path); return os.IsNotExist(err) },time.Second,5*time.Millisecond)
			const pending = "control room: retain the saved command and use normal admission"
			require.NoError(t, f.inbox.Put(f.run,pending))

			f.inbox.Pump(t.Context())

			select {
			case got := <-delivered:
				require.NoError(t,got.err)
				require.Equal(t,pending,got.text)
			case <-ctx.Done():
				t.Fatal("the existing waiter did not receive the pending line")
			}
			require.Empty(t,f.room.lines())
			require.Empty(t,inboxLines(t,f.run.WorktreeBase))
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

func TestRunInbox_AntigravityWakesOnlyAnIdlePrompt(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		screen string
		woken  bool
	}{
		"idle prompt":   {screen: agyReadyScreen, woken: true},
		"running turn":  {screen: "──────\n> \n──────\nesc to cancel        auto · Gemini 4 Neon · high\n"},
		"owner's draft": {screen: "──────\n> keep my draft\n──────\n        auto · Gemini 4 Neon · high\n"},
		"trust dialog":  {screen: agyTrustScreen},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRunInboxFixture(t)
			f.room.harness = "antigravity"
			f.room.screen = c.screen
			require.NoError(t, f.inbox.Put(f.run, "pending message"))
			f.now = f.now.Add(2 * time.Minute)

			f.inbox.Pump(t.Context())

			if c.woken {
				require.Len(t, f.room.lines(), 1)
				require.Contains(t, f.room.lines()[0], "autopilot inbox wait --run ACM-5")
				return
			}
			require.Empty(t, f.room.lines())
		})
	}
}

const tellText = "the Linear app is in the project channel"

// tellRuns is a fake run deliverer: the lines it delivered, or the error it fails with.
type tellRuns struct {
	lines []string
	err   error
}

func (r *tellRuns) Deliver(_ context.Context, _ domain.IssueKey, line string) error {
	if r.err != nil {
		return r.err
	}
	r.lines = append(r.lines, line)
	return nil
}

// tellHostWaits is a fake host-wait store: the runs whose wait it closed, or the error it fails with.
type tellHostWaits struct {
	ended []domain.IssueKey
	err   error
}

func (h *tellHostWaits) End(_ context.Context, key domain.IssueKey) error {
	if h.err != nil {
		return h.err
	}
	h.ended = append(h.ended, key)
	return nil
}

func TestTellHandler_DeliversTheLineAndClosesTheHostWait(t *testing.T) {
	t.Parallel()
	runs := &tellRuns{}
	waits := &tellHostWaits{}

	resp := socket.NewTellHandler(runs, waits)(t.Context(), socket.Request{Verb: socket.VerbTell, Key: string(inboxRunKey), Text: tellText})

	require.Equal(t, socket.CodeOK, resp.Code, resp.Error)
	require.Equal(t, []string{fmt.Sprintf("control room: %s; continue the run", tellText)}, runs.lines)
	require.Equal(t, []domain.IssueKey{inboxRunKey}, waits.ended)
}

func TestTellHandler_AFailedDeliveryKeepsTheHostWaitForTheNextTell(t *testing.T) {
	t.Parallel()
	runs := &tellRuns{err: errors.New("the run session is gone")}
	waits := &tellHostWaits{}
	tell := socket.NewTellHandler(runs, waits)
	req := socket.Request{Verb: socket.VerbTell, Key: string(inboxRunKey), Text: tellText}

	resp := tell(t.Context(), req)
	require.Equal(t, socket.CodeError, resp.Code)
	require.Empty(t, waits.ended, "a line that did not arrive must keep the host wait")

	runs.err = nil
	resp = tell(t.Context(), req)

	require.Equal(t, socket.CodeOK, resp.Code, resp.Error)
	require.Equal(t, []domain.IssueKey{inboxRunKey}, waits.ended)
}

func TestTellHandler_AHostWaitThatCannotCloseIsAnErrorAfterTheLineArrived(t *testing.T) {
	t.Parallel()
	runs := &tellRuns{}
	waits := &tellHostWaits{err: errors.New("database is locked")}

	resp := socket.NewTellHandler(runs, waits)(t.Context(), socket.Request{Verb: socket.VerbTell, Key: string(inboxRunKey), Text: tellText})

	require.Equal(t, socket.CodeError, resp.Code)
	require.Contains(t, resp.Error, string(inboxRunKey))
	require.Len(t, runs.lines, 1, "the line is delivered before the wait closes")
}

type failingHostWaitOpener struct{}

func (failingHostWaitOpener) Open(context.Context, domain.IssueKey, string, time.Time) error {
	return errors.New("database is locked")
}

func TestHostWaitHandler_AWaitThatCannotBeRecordedIsAnError(t *testing.T) {
	// fails when the control room hears that a host wait is open although the store refused it
	t.Parallel()
	run := domain.Run{IssueKey: inboxRunKey, Phase: "implementing"}

	resp := socket.NewHostWaitHandler(inboxRuns{run: run}, failingHostWaitOpener{}, time.Now)(t.Context(), socket.Request{Verb: socket.VerbHostWait, Key: string(inboxRunKey), Text: tellText})

	require.Equal(t, socket.CodeError, resp.Code)
	require.Contains(t, resp.Error, string(inboxRunKey))
	require.Empty(t, resp.Output)
}
