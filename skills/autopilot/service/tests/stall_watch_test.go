package tests

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/proc"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/transcript"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	stallKey     domain.IssueKey = "ACM-9"
	stallChannel                 = "C1"
	stallQuiet                   = 10 * time.Minute
	stallSession                 = "S1"
	stallAgent                   = "agent-1"
	stallCompleteReport          = "### Status\ndone\n### Summary\nCompleted the worker action.\n### Files Modified\nrepo/source.go\n### Tests\ngo test ./... exit=0\n### Risks\nnone\n### Verdict\nPASS\n### Completion\nAC1 done\n### Blocking\nnone\n"
)

// stallFakes are the fakes the stall watch reads and acts on.
type stallFakes struct {
	mu       sync.Mutex
	runs     []domain.Run
	loops    map[domain.IssueKey]map[domain.Loop]int
	text     string
	cpu      time.Duration
	running  []domain.IssueKey
	askOpen  bool
	killed   []int
	unstuck  []domain.IssueKey
	stuckWhy []string
	tools    []int
	nudged   []domain.IssueKey
	lines    []string
	faults   []string
	nudgeErr error
	faultErr error
}

func (f *stallFakes) ListActive(context.Context) ([]domain.Run, error) { return f.runs, nil }
func (f *stallFakes) Loops(_ context.Context, key domain.IssueKey) (map[domain.Loop]int, error) {
	if f.loops == nil || f.loops[key] == nil {
		return map[domain.Loop]int{}, nil
	}
	return f.loops[key], nil
}
func (f *stallFakes) Text(context.Context, string) (string, error)     { return f.text, nil }
func (f *stallFakes) Under(context.Context, string) ([]int, error)     { return []int{11, 12}, nil }
func (f *stallFakes) Tools(context.Context, string) ([]int, error)     { return f.tools, nil }
func (f *stallFakes) CPUTime(context.Context, []int) (time.Duration, error) {
	return f.cpu, nil
}
func (f *stallFakes) Kill(pids []int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, pids...)
	return nil
}
func (f *stallFakes) Running() []domain.IssueKey { return f.running }
func (f *stallFakes) FindOpen(context.Context, domain.IssueKey) (domain.Ask, error) {
	if f.askOpen {
		return domain.Ask{}, nil
	}
	return domain.Ask{}, domain.ErrNotFound
}
func (f *stallFakes) Unstick(_ context.Context, run domain.Run, _ config.Project) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unstuck = append(f.unstuck, run.IssueKey)
	return nil
}
func (f *stallFakes) Stuck(_ context.Context, _ domain.Run, cause string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stuckWhy = append(f.stuckWhy, cause)
}

func (f *stallFakes) Put(run domain.Run, line string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nudged = append(f.nudged, run.IssueKey)
	f.lines = append(f.lines, line)
	return f.nudgeErr
}

func (f *stallFakes) Send(_ context.Context, _ string, line string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = append(f.faults, line)
	return f.faultErr
}

type stallFixture struct {
	t        *testing.T
	fakes    *stallFakes
	base     string
	projects string
	now      time.Time
	watch    *usecase.StallWatch
	data     usecase.StallWatchData
}

func newStallFixture(t *testing.T) *stallFixture {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "run"), 0o755))
	f := &stallFixture{
		t:        t,
		base:     base,
		projects: t.TempDir(),
		// the clock starts after the real time: the files it touches are newer than the ones the test made
		now: time.Now().Add(time.Hour).Truncate(time.Second),
		fakes: &stallFakes{
			text: "✻ Working… (12s · 1.2k tokens)\n❯ \n Main · Opus 5.5 · 30% · cpu 44%",
			runs: []domain.Run{{IssueKey: stallKey, ChannelID: stallChannel, SessionID: stallSession, AgentSession: stallAgent,
				WorktreeBase: base, Phase: "implementing"}},
		},
	}
	f.data = usecase.StallWatchData{
		Runs: f.fakes, Steps: f.fakes, Asks: f.fakes, Inbox: f.fakes, Control: f.fakes,
		Progress: (transcript.Activity{ClaudeProjects: f.projects, OpenCodeDB: filepath.Join(t.TempDir(), "absent.db")}).RunProgress,
		Tick: time.Minute, Quiet: stallQuiet, Recovery: 5 * time.Minute, MaxNudges: 2,
		Now: func() time.Time { return f.now },
	}
	f.watch = usecase.NewStallWatch(f.data)
	return f
}

// look moves the clock on and lets the watch look once.
func (f *stallFixture) look(d time.Duration) {
	f.now = f.now.Add(d)
	require.NoError(f.t, f.watch.Tick(context.Background()))
}

// touch changes a file at the fixture's clock.
func (f *stallFixture) touch(path string) {
	require.NoError(f.t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(f.t, os.WriteFile(path, []byte(f.now.String()), 0o644))
	require.NoError(f.t, os.Chtimes(path, f.now, f.now))
}

func TestStallWatch_ARunWithNoProgressGetsANativeNudgeWithoutRestart(t *testing.T) {
	f := newStallFixture(t)
	f.fakes.tools = []int{12}
	f.look(0)

	f.look(stallQuiet - time.Minute)
	require.Empty(t, f.fakes.nudged, "not quiet long enough yet")
	f.look(time.Minute)

	require.Equal(t, []domain.IssueKey{stallKey}, f.fakes.nudged)
	require.Contains(t, f.fakes.lines[0], "Keep the same worker IDs")
	require.Empty(t, f.fakes.unstuck)
	require.Empty(t, f.fakes.killed)
}

func TestStallWatch_NewDigitsOnTheScreenAreNoProgress(t *testing.T) {
	f := newStallFixture(t)
	f.look(0)
	f.fakes.text = "✻ Working… (48s · 9.9k tokens)\n❯ \n Main · Opus 5.5 · 31% · cpu 71%"

	f.look(stallQuiet)

	require.Equal(t, []domain.IssueKey{stallKey}, f.fakes.nudged)
}

func TestStallWatch_InboxAndStatusChurnCannotHideAStall(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"inbox", "status", "renderer", "cpu", "cpu reset"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			f.fakes.cpu = time.Minute
			f.look(0)
			f.look(stallQuiet / 2)
			switch name {
			case "inbox":
				f.touch(filepath.Join(f.base, "run", "inbox.md"))
			case "status":
				f.touch(filepath.Join(f.base, "run", "status.json"))
			case "renderer":
				f.fakes.text = "Waiting for builder notification\nGPU unavailable · cpu 15% · updated"
			case "cpu":
				f.fakes.cpu += time.Minute
			case "cpu reset":
				f.fakes.cpu = 0
			}

			f.look(stallQuiet / 2)

			require.NotEmpty(t, f.fakes.nudged, "housekeeping must not hide a stalled run")
		})
	}
}

func TestStallWatch_EachKindOfProgressKeepsTheSession(t *testing.T) {
	cases := map[string]func(f *stallFixture){
		"a completed report": func(f *stallFixture) {
			path := filepath.Join(f.base, "run", "builder-2.md")
			f.touch(path)
			require.NoError(t, os.WriteFile(path, []byte(stallCompleteReport), 0o644))
		},
		"a product file":          func(f *stallFixture) { f.touch(filepath.Join(f.base, "repo", "source.go")) },
		"a mission checkpoint":    func(f *stallFixture) { f.touch(filepath.Join(f.base, "run", "checkpoints", "builder-1.md")) },
		"a working child transcript": func(f *stallFixture) {
			path := filepath.Join(f.projects, "project", stallAgent, "subagents", "agent-a1.jsonl")
			f.touch(path)
			require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"tool_use","id":"edit-1","name":"Edit","input":{"file_path":"repo/source.go"}}]}}`, f.now.Format(time.RFC3339Nano))), 0o644))
		},
	}
	for name, progress := range cases {
		t.Run(name, func(t *testing.T) {
			f := newStallFixture(t)
			f.look(0)

			f.look(stallQuiet / 2)
			progress(f)
			f.look(stallQuiet / 2)
			f.look(stallQuiet/2 + time.Minute)

			require.Empty(t, f.fakes.nudged)
		})
	}
}

func TestStallWatch_ARunThatWaitsByDesignNeverStartsAgain(t *testing.T) {
	cases := map[string]func(f *stallFixture){
		"its PR waits for the owner": func(f *stallFixture) { f.fakes.runs[0].Phase = "pr" },
		"it is paused":               func(f *stallFixture) { f.fakes.runs[0].Pause = domain.PauseLane },
		"its gate runs":              func(f *stallFixture) { f.fakes.running = []domain.IssueKey{stallKey} },
		"it asked the owner":         func(f *stallFixture) { f.fakes.askOpen = true },
		"resource freeze":           func(f *stallFixture) { f.fakes.runs[0].Pause = domain.PauseFrozen },
		"owner test pause":          func(f *stallFixture) { f.fakes.runs[0].Pause = domain.PauseTest },
		"dependency wait": func(f *stallFixture) {
			f.fakes.runs[0].Phase = "blocked"
			f.data.Blockers = func(context.Context, []string) (map[string][]linear.IssueRef, error) {
				return map[string][]linear.IssueRef{string(stallKey): {{Key: "ACM-1", StateType: "started"}}}, nil
			}
			f.watch = usecase.NewStallWatch(f.data)
		},
		"owner document approval": func(f *stallFixture) {
			f.data.Waiting = func(domain.Run) (bool, error) { return true, nil }
			f.watch = usecase.NewStallWatch(f.data)
		},
	}
	for name, wait := range cases {
		t.Run(name, func(t *testing.T) {
			f := newStallFixture(t)
			wait(f)
			f.look(0)

			f.look(stallQuiet * 3)

			require.Empty(t, f.fakes.nudged)
			require.Empty(t, f.fakes.faults)
		})
	}
}

func stallStopRun(f *stallFixture, pause domain.Pause) *repository.Run {
	ctx := f.t.Context()
	db, err := repository.Open(ctx, filepath.Join(f.t.TempDir(), repository.DBFileName))
	require.NoError(f.t, err)
	f.t.Cleanup(func() { require.NoError(f.t, db.Close()) })
	runs := repository.NewRun(db)
	run := f.fakes.runs[0]
	run.Product = "widgets"
	run.RequestTS = "1.1"
	_, err = runs.Create(ctx, run, f.now)
	require.NoError(f.t, err)
	require.NoError(f.t, runs.SetSession(ctx, run.IssueKey, run.SessionID, run.WorktreeBase, f.now))
	require.NoError(f.t, runs.SetPause(ctx, run.IssueKey, pause, nil, f.now))
	f.data.Runs = runs
	return runs
}

func stallStopWatchData(f *stallFixture, runs *repository.Run, machine *stopTestMachine) usecase.ResourceWatchData {
	return usecase.ResourceWatchData{
		Runs: runs, ProcessControl: machine, StopJournal: repository.NewStopJournal(f.t.TempDir()),
		Guard: usecase.NewAsk(usecase.AskData{}), Now: f.data.Now,
		Processes: &fakeDevice{}, Waker: &fakeWaker{},
	}
}

func TestStallWatch_RepairsAnUnexpectedStopWithoutChangingTheWait(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	runs := stallStopRun(f, domain.PauseLane)
	machine := newStopTestMachine()
	orphan := machine.add(461, 'T', f.base)
	f.data.RepairStopped = usecase.NewResourceWatch(stallStopWatchData(f, runs, machine)).RepairStopped
	f.watch = usecase.NewStallWatch(f.data)
	before, err := runs.FindByKey(t.Context(), stallKey)
	require.NoError(t, err)

	f.look(stallQuiet)

	require.Equal(t, byte('S'), machine.instances[orphan.PID].State)
	require.Equal(t, []domain.ProcessIdentity{orphan}, machine.signals)
	after, err := runs.FindByKey(t.Context(), stallKey)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.unstuck)
}

func TestStallWatch_AnUnexpectedStopThatCannotContinueIsAHealthFault(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	runs := stallStopRun(f, domain.PauseLane)
	machine := newStopTestMachine()
	orphan := machine.add(462, 'T', f.base)
	machine.before = func(context.Context, domain.ProcessIdentity, syscall.Signal) error { return syscall.EACCES }
	f.data.RepairStopped = usecase.NewResourceWatch(stallStopWatchData(f, runs, machine)).RepairStopped
	f.watch = usecase.NewStallWatch(f.data)

	f.look(0)
	f.look(stallQuiet)

	require.Len(t, f.fakes.faults, 1)
	require.Contains(t, f.fakes.faults[0], "health checks keep failing")
	require.Equal(t, byte('T'), machine.instances[orphan.PID].State)
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.unstuck)
	run, err := runs.FindByKey(t.Context(), stallKey)
	require.NoError(t, err)
	require.Equal(t, domain.PauseLane, run.Pause)
}

type stopHealthGuard struct {
	usecase.IRunGuard
	first  sync.Once
	freeze func()
}

func (g *stopHealthGuard) LockRun(key domain.IssueKey) func() {
	unlock := g.IRunGuard.LockRun(key)
	g.first.Do(g.freeze)
	return unlock
}

func TestStallWatch_UsesTheFreezeThatWonTheRunGuard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newStallFixture(t)
	runs := stallStopRun(f, domain.PauseLane)
	machine := newStopTestMachine()
	orphan := machine.add(463, 'T', f.base)
	data := stallStopWatchData(f, runs, machine)
	require.NoError(t, data.StopJournal.SaveStops(ctx, stallKey, []domain.ProcessIdentity{orphan}))
	var freezeErr error
	data.Guard = &stopHealthGuard{IRunGuard: data.Guard, freeze: func() {
		freezeErr = runs.SetPause(ctx, stallKey, domain.PauseFrozen, []int{orphan.PID}, f.now)
	}}
	f.data.RepairStopped = usecase.NewResourceWatch(data).RepairStopped
	f.watch = usecase.NewStallWatch(f.data)

	f.look(0)

	require.NoError(t, freezeErr)
	run, err := runs.FindByKey(ctx, stallKey)
	require.NoError(t, err)
	require.Equal(t, domain.PauseFrozen, run.Pause)
	require.Equal(t, byte('T'), machine.instances[orphan.PID].State)
	require.Empty(t, machine.signals)

	require.NoError(t, runs.SetPause(ctx, stallKey, domain.PauseLane, nil, f.now))
	f.look(time.Minute)

	require.Equal(t, byte('S'), machine.instances[orphan.PID].State)
	require.Equal(t, []domain.ProcessIdentity{orphan}, machine.signals)
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.unstuck)
}

func TestStallWatch_NudgesHaveCooldownAndEscalateOnceWithoutAResponse(t *testing.T) {
	f := newStallFixture(t)
	f.look(0)

	f.look(stallQuiet)
	f.look(4 * time.Minute)
	require.Len(t, f.fakes.nudged, 1)
	f.look(time.Minute)
	require.Len(t, f.fakes.nudged, 2)
	require.Empty(t, f.fakes.faults)
	f.look(5 * time.Minute)
	f.look(stallQuiet)
	require.Len(t, f.fakes.faults, 1)
	require.Contains(t, f.fakes.faults[0], "no meaningful work after 2 health nudges")
	require.Empty(t, f.fakes.unstuck)
	require.Empty(t, f.fakes.killed)
}

func TestStallWatch_DeliveryAndHealthTranscriptChurnDoNotConfirmRecovery(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	f.look(0)
	f.look(stallQuiet)
	for range 2 {
		f.touch(filepath.Join(f.base, "run", "inbox.md"))
		path := filepath.Join(f.projects, "project", fmt.Sprintf("%s.jsonl", stallAgent))
		f.touch(path)
		require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"text","text":"Health message received"},{"type":"tool_use","id":"health","name":"Bash","input":{"command":"autopilot inbox wait --run ACM-9"}}]}}`, f.now.Format(time.RFC3339Nano))), 0o644))
		f.fakes.cpu += time.Minute
		f.look(5 * time.Minute)
	}
	require.Len(t, f.fakes.nudged, 2)
	require.Len(t, f.fakes.faults, 1)
}

func TestStallWatch_TakenFaultWithoutProgressGetsBoundedReminders(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"stalled worker", "unchanged busy shell", "failed activity read", "failed wait read"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			const reminder = 30 * time.Minute
			f := newStallFixture(t)
			queue := newQueueFixture()
			f.data.Control = queue.queue
			switch kind {
			case "unchanged busy shell":
				f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
					return transcript.Progress{Busy: true}, nil
				}
			case "failed activity read":
				f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
					return transcript.Progress{}, errors.New("native store unavailable")
				}
			case "failed wait read":
				f.data.Waiting = func(domain.Run) (bool, error) {
					return false, errors.New("wait state unavailable")
				}
			}
			f.watch = usecase.NewStallWatch(f.data)
			f.look(0)
			if kind == "stalled worker" {
				f.look(stallQuiet)
				f.look(5 * time.Minute)
				f.look(5 * time.Minute)
				require.Len(t, f.fakes.nudged, 2)
			} else if kind == "unchanged busy shell" {
				f.look(30 * time.Minute)
			} else {
				f.look(stallQuiet)
			}
			first := queue.taken(t)
			require.Len(t, first, 1)
			require.Contains(t, first[0], "autopilot fault ACM-9:")

			for range 2 {
				for range 10 {
					f.touch(filepath.Join(f.base, "run", "inbox.md"))
					f.look(time.Second)
				}
				f.look(reminder - 11*time.Second)
				require.Empty(t, queue.taken(t), "receipt and quick ticks must not cause another fault")
				f.look(time.Second)
				lines := queue.taken(t)
				require.Len(t, lines, 1, "taking a fault without meaningful work must not suppress later reminders")
				if kind == "unchanged busy shell" {
					require.Contains(t, lines[0], "read-only liveness audit")
					require.Contains(t, lines[0], "Do not interrupt or restart")
				}
			}
			require.LessOrEqual(t, len(f.fakes.nudged), 2)
			require.Empty(t, f.fakes.killed)
			require.Empty(t, f.fakes.unstuck)
		})
	}
}

func TestStallWatch_ProgressOrValidWaitResolvesAnEscalatedFault(t *testing.T) {
	t.Parallel()
	for _, recovery := range []string{"product work", "completed report", "native activity", "owner test", "proof", "owner question", "valid wait"} {
		t.Run(recovery, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			var activity time.Time
			waiting := false
			f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
				return transcript.Progress{At: activity}, nil
			}
			f.data.Waiting = func(domain.Run) (bool, error) { return waiting, nil }
			f.watch = usecase.NewStallWatch(f.data)
			f.look(0)
			f.look(stallQuiet)
			f.look(5 * time.Minute)
			f.look(5 * time.Minute)
			require.Len(t, f.fakes.faults, 1)

			f.now = f.now.Add(30 * time.Minute)
			switch recovery {
			case "product work":
				f.touch(filepath.Join(f.base, "repo", "source.go"))
			case "completed report":
				require.NoError(t, os.WriteFile(filepath.Join(f.base, "run", "builder-1.md"), []byte(stallCompleteReport), 0o644))
			case "native activity":
				activity = f.now
			case "owner test":
				f.fakes.runs[0].Pause = domain.PauseTest
			case "proof":
				f.fakes.running = []domain.IssueKey{stallKey}
			case "owner question":
				f.fakes.askOpen = true
			case "valid wait":
				waiting = true
			}
			f.look(0)
			require.Len(t, f.fakes.faults, 1, "recovery must stop the due reminder")
			require.Len(t, f.fakes.nudged, 2)
			if recovery == "owner test" || recovery == "proof" || recovery == "owner question" || recovery == "valid wait" {
				f.look(time.Hour)
				require.Len(t, f.fakes.faults, 1)
				f.fakes.runs[0].Pause = domain.PauseNone
				f.fakes.running = nil
				f.fakes.askOpen = false
				waiting = false
				f.look(0)
			}
			f.look(stallQuiet - time.Second)
			require.Len(t, f.fakes.nudged, 2)
			f.look(time.Second)
			require.Len(t, f.fakes.nudged, 3)
			require.Contains(t, f.fakes.lines[2], "health check 1")
			require.Len(t, f.fakes.faults, 1)
		})
	}
}

func TestStallWatch_HealthyReadsWithoutProgressDoNotResolveAFault(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"activity", "wait"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			failed := true
			f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
				if failed && kind == "activity" {
					return transcript.Progress{}, errors.New("activity unavailable")
				}
				return transcript.Progress{}, nil
			}
			f.data.Waiting = func(domain.Run) (bool, error) {
				if failed && kind == "wait" {
					return false, errors.New("wait state unavailable")
				}
				return false, nil
			}
			f.watch = usecase.NewStallWatch(f.data)
			f.look(0)
			f.look(stallQuiet)
			require.Len(t, f.fakes.faults, 1)

			failed = false
			f.look(0)
			f.look(30*time.Minute - time.Second)
			require.Len(t, f.fakes.faults, 1)
			require.Empty(t, f.fakes.nudged)
			f.look(time.Second)
			require.Len(t, f.fakes.faults, 2, "a readable store is not proof of useful work")
			require.Empty(t, f.fakes.nudged)
		})
	}
}

func TestStallWatch_FailedReminderRetriesAtRecoveryAndSuccessRestartsBackoff(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"stalled worker", "unchanged busy shell", "failed activity read"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			switch kind {
			case "unchanged busy shell":
				f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
					return transcript.Progress{Busy: true}, nil
				}
			case "failed activity read":
				f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
					return transcript.Progress{}, errors.New("activity unavailable")
				}
			}
			f.watch = usecase.NewStallWatch(f.data)
			f.look(0)
			if kind == "stalled worker" {
				f.look(stallQuiet)
				f.look(5 * time.Minute)
				f.look(5 * time.Minute)
			} else {
				f.look(30 * time.Minute)
			}
			require.Len(t, f.fakes.faults, 1)
			f.fakes.faultErr = errors.New("control room unavailable")
			f.look(30 * time.Minute)
			require.Len(t, f.fakes.faults, 2)
			f.fakes.faultErr = nil
			f.look(5*time.Minute - time.Second)
			require.Len(t, f.fakes.faults, 2)
			f.look(time.Second)
			require.Len(t, f.fakes.faults, 3)
			f.look(30*time.Minute - time.Second)
			require.Len(t, f.fakes.faults, 3)
			f.look(time.Second)
			require.Len(t, f.fakes.faults, 4)
		})
	}
}

func TestStallWatch_RemindersRespectLongerRecoveryCooldown(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	f.data.Recovery = time.Hour
	f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
		return transcript.Progress{Busy: true}, nil
	}
	f.watch = usecase.NewStallWatch(f.data)
	f.look(0)
	f.look(30 * time.Minute)
	require.Len(t, f.fakes.faults, 1)
	f.look(time.Hour - time.Second)
	require.Len(t, f.fakes.faults, 1)
	f.look(time.Second)
	require.Len(t, f.fakes.faults, 2)
}

func TestStallWatch_MeaningfulWorkConfirmsRecoveryAndStartsANewQuietWindow(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	f.look(0)
	f.look(stallQuiet)
	f.touch(filepath.Join(f.base, "repo", "source.go"))
	f.look(time.Minute)
	f.look(stallQuiet - time.Minute)
	require.Len(t, f.fakes.nudged, 1)
	require.Empty(t, f.fakes.faults)
	f.look(time.Minute)
	require.Len(t, f.fakes.nudged, 2)
	require.Contains(t, f.fakes.lines[1], "health check 1")
}

func TestStallWatch_FailedNudgesRetryThenEscalateAndFailedEscalationRetries(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	f.fakes.nudgeErr = errors.New("inbox unavailable")
	f.fakes.faultErr = errors.New("control room unavailable")
	f.look(0)
	f.look(stallQuiet)
	f.look(time.Minute)
	require.Len(t, f.fakes.nudged, 1)
	f.look(4 * time.Minute)
	require.Len(t, f.fakes.nudged, 2)
	f.look(5 * time.Minute)
	require.Len(t, f.fakes.faults, 1)
	f.fakes.faultErr = nil
	f.look(5 * time.Minute)
	f.look(stallQuiet)
	require.Len(t, f.fakes.faults, 2)
}

func TestStallWatch_OneTimedOutWorkerCheckDoesNotHoldOtherRuns(t *testing.T) {
	t.Parallel()
	const otherKey domain.IssueKey = "ACM-10"
	f := newStallFixture(t)
	other := f.fakes.runs[0]
	other.IssueKey = otherKey
	other.WorktreeBase = t.TempDir()
	f.fakes.runs = append(f.fakes.runs, other)
	f.data.CheckTimeout = 50 * time.Millisecond
	f.data.Progress = func(ctx context.Context, run domain.Run) (transcript.Progress, error) {
		if run.WorktreeBase == f.base {
			<-ctx.Done()
			return transcript.Progress{}, ctx.Err()
		}
		return transcript.Progress{}, nil
	}
	f.watch = usecase.NewStallWatch(f.data)
	f.look(0)
	f.look(stallQuiet)
	require.Equal(t, []domain.IssueKey{otherKey}, f.fakes.nudged)
	require.Len(t, f.fakes.faults, 1)
	require.Contains(t, f.fakes.faults[0], "health checks keep failing or timing out")
}

func TestStallWatch_NativeInboxWakesTheParentInBothHarnessesButReceiptIsNotRecovery(t *testing.T) {
	t.Parallel()
	for _, harness := range []string{"claude", "opencode"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			room := &runRoom{harness: harness, screen: "bypass permissions on\n" + screenWithInput("")}
			if harness == "opencode" {
				room.screen = openCodeDeviceScreen
			}
			inbox := usecase.NewRunInbox(usecase.RunInboxData{Runs: inboxRuns{run: f.fakes.runs[0]}, Sessions: room, Now: func() time.Time { return f.now }})
			f.data.Inbox = inbox
			f.watch = usecase.NewStallWatch(f.data)
			f.look(0)
			f.look(stallQuiet)

			inbox.Pump(t.Context())
			require.Len(t, room.lines(), 1)
			require.Contains(t, room.lines()[0], "autopilot inbox wait --run ACM-9")
			line, err := inbox.Take(t.Context(), stallKey)
			require.NoError(t, err)
			require.Contains(t, line, "health check 1")
			f.look(5 * time.Minute)
			line, err = inbox.Take(t.Context(), stallKey)
			require.NoError(t, err)
			require.Contains(t, line, "health check 2")
			f.look(5 * time.Minute)
			require.Len(t, f.fakes.faults, 1)
			require.Empty(t, f.fakes.unstuck)
			require.Empty(t, f.fakes.killed)
		})
	}
}

func TestStallWatch_NativeBusyMetadataGetsAnAuditWithoutInterruptingTests(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
		return transcript.Progress{Busy: true}, nil
	}
	f.watch = usecase.NewStallWatch(f.data)
	f.look(0)
	f.look(4 * stallQuiet)
	require.Empty(t, f.fakes.nudged)
	require.Len(t, f.fakes.faults, 1)
	require.Contains(t, f.fakes.faults[0], "read-only liveness audit")
	require.Empty(t, f.fakes.killed)
	require.Empty(t, f.fakes.unstuck)
}

func TestStallWatch_ProductWorkPreventsEscalationDuringNativeStoreFailure(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	f.data.Progress = func(context.Context, domain.Run) (transcript.Progress, error) {
		return transcript.Progress{}, errors.New("store unavailable")
	}
	f.watch = usecase.NewStallWatch(f.data)
	f.look(0)
	for range 3 {
		f.now = f.now.Add(stallQuiet)
		f.touch(filepath.Join(f.base, "repo", "source.go"))
		f.look(0)
	}
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.faults)
}

func TestStallWatch_UnchangedNativeShellRecordsRequireBoundedLivenessAudit(t *testing.T) {
	t.Parallel()
	for _, harness := range []string{"claude", "opencode"} {
		for _, state := range []string{"process exited", "long test running", "explicit proof running"} {
			t.Run(fmt.Sprintf("%s/%s", harness, state), func(t *testing.T) {
				t.Parallel()
				f := newStallFixture(t)
				testFile := filepath.Join(f.base, "repo", "long-test")
				require.NoError(t, os.MkdirAll(filepath.Dir(testFile), 0o755))
				require.NoError(t, os.WriteFile(testFile, []byte("#!/bin/sh\nread line || true\n"), 0o755))
				command := exec.Command("sh", testFile)
				command.Dir = f.base
				input, err := command.StdinPipe()
				require.NoError(t, err)
				require.NoError(t, command.Start())
				if state == "process exited" {
					require.NoError(t, input.Close())
					require.NoError(t, command.Wait())
					require.True(t, command.ProcessState.Exited())
				} else {
					defer func() {
						require.NoError(t, input.Close())
						require.NoError(t, command.Wait())
					}()
				}
				if state == "explicit proof running" {
					f.fakes.running = []domain.IssueKey{stallKey}
				}
				at := f.now.Add(-time.Hour)
				if harness == "claude" {
					path := filepath.Join(f.projects, "project", stallAgent, "subagents", "child.jsonl")
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					record := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"tool_use","id":"long-test","name":"Bash","input":{"command":%q}}]}}`, at.Format(time.RFC3339Nano), testFile)
					require.NoError(t, os.WriteFile(path, []byte(record), 0o644))
				} else {
					dbPath := NewOpenCodeV2Store(t)
					db, err := sql.Open("sqlite", dbPath)
					require.NoError(t, err)
					defer db.Close()
					AddOpenCodeV2Session(t, db, OpenCodeV2Session{ID: "parent", Directory: f.base, Created: 1})
					AddOpenCodeV2Session(t, db, OpenCodeV2Session{ID: "child", Parent: "parent", Directory: f.base, Created: 2})
					AddOpenCodeV2Part(t, db, OpenCodeV2Part{Message: "long-test-message", Session: "child", Created: at.UnixMilli(), Data: OpenCodeV2Tool(OpenCodeV2ToolData{ID: "long-test", Name: "shell", Status: "running", Input: map[string]any{"command": testFile}, Created: at.UnixMilli()})})
					f.fakes.runs[0].AgentSession = ""
					f.data.Progress = (transcript.Activity{OpenCodeDB: dbPath}).RunProgress
				}
				f.watch = usecase.NewStallWatch(f.data)

				f.look(0)
				f.look(29 * time.Minute)
				require.Empty(t, f.fakes.faults)
				f.look(time.Minute)
				for range 9 {
					f.look(10 * time.Minute)
				}

				if state == "explicit proof running" {
					require.Empty(t, f.fakes.faults)
				} else {
					require.Len(t, f.fakes.faults, 4, "unchanged busy metadata must receive read-only reminders every 30 minutes")
				}
				require.Empty(t, f.fakes.nudged)
				require.Empty(t, f.fakes.killed)
				require.Empty(t, f.fakes.unstuck)
				pids, err := proc.New().Under(t.Context(), f.base)
				require.NoError(t, err)
				if state == "process exited" {
					require.NotContains(t, pids, command.Process.Pid)
				} else {
					require.Contains(t, pids, command.Process.Pid, "the health audit must leave the real long test alive")
				}
			})
		}
	}
}

func TestStallWatch_CompleteWorkerReportsConfirmRecoveryButTimestampChurnDoesNot(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"builder", "qa", "reviewer"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			f.look(0)
			f.look(stallQuiet)
			path := filepath.Join(f.base, "run", fmt.Sprintf("%s-1.md", role))
			require.NoError(t, os.WriteFile(path, []byte(stallCompleteReport), 0o644))
			f.look(time.Minute)
			f.look(stallQuiet - time.Minute)
			require.Len(t, f.fakes.nudged, 1)
			require.NoError(t, os.Chtimes(path, f.now, f.now))
			f.look(time.Minute)
			require.Len(t, f.fakes.nudged, 2)
			require.Contains(t, f.fakes.lines[1], "health check 1")
			f.look(5 * time.Minute)
			f.look(5 * time.Minute)
			require.Len(t, f.fakes.faults, 1)
		})
	}
}

func TestStallWatch_ReplacingACompletedReportWithAnAcknowledgementCannotConfirmRecovery(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	path := filepath.Join(f.base, "run", "builder-1.md")
	require.NoError(t, os.WriteFile(path, []byte(stallCompleteReport), 0o644))
	f.look(0)
	f.look(stallQuiet)
	require.NoError(t, os.WriteFile(path, []byte("Health nudge received; checking the worker."), 0o644))
	f.look(5 * time.Minute)
	require.NoError(t, os.WriteFile(path, []byte(stallCompleteReport), 0o644))
	f.look(5 * time.Minute)

	require.Len(t, f.fakes.nudged, 2)
	require.Len(t, f.fakes.faults, 1)
}

func TestStallWatch_AdministrativeAcknowledgementsCannotConfirmRecovery(t *testing.T) {
	t.Parallel()
	for _, administrative := range []string{"run-log.md", "qa-output.log", "builder-1.md", "Skill", "Read run log", "Read mission report", "Write run log", "TodoWrite"} {
		t.Run(administrative, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			f.look(0)
			f.look(stallQuiet)
			for range 2 {
				f.now = f.now.Add(5 * time.Minute)
				switch administrative {
				case "run-log.md", "qa-output.log", "builder-1.md":
					f.touch(filepath.Join(f.base, "run", administrative))
				default:
					tool, path := administrative, ""
					switch administrative {
					case "Read run log":
						tool, path = "Read", filepath.Join(f.base, "run", "run-log.md")
					case "Read mission report":
						tool, path = "Read", filepath.Join(f.base, "run", "builder-1.md")
					case "Write run log":
						tool, path = "Write", filepath.Join(f.base, "run", "run-log.md")
					}
					native := filepath.Join(f.projects, "project", fmt.Sprintf("%s.jsonl", stallAgent))
					require.NoError(t, os.MkdirAll(filepath.Dir(native), 0o755))
					record := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"content":[{"type":"tool_use","id":"ack","name":%q,"input":{"file_path":%q}}]}}`, f.now.Format(time.RFC3339Nano), tool, path)
					require.NoError(t, os.WriteFile(native, []byte(record), 0o644))
				}
				f.look(0)
			}

			require.Len(t, f.fakes.nudged, 2, "an acknowledgement must not reset the nudge count")
			require.Len(t, f.fakes.faults, 1)
		})
	}
}

func TestStallWatch_OpenLinearBlockerTreatsActiveRunAsWaitingAndResetsFaults(t *testing.T) {
	// prevents false health nudges and escalations when an active run waits on an open Linear blocked-by relation
	t.Parallel()
	const blockerKey = "ACM-163"

	t.Run("open blocker states suppress nudges and escalations", func(t *testing.T) {
		t.Parallel()
		for _, stateType := range []string{"triage", "backlog", "unstarted", "started"} {
			t.Run(stateType, func(t *testing.T) {
				t.Parallel()
				f := newStallFixture(t)
				f.fakes.runs[0].Phase = "planning"
				f.data.Blockers = func(_ context.Context, keys []string) (map[string][]linear.IssueRef, error) {
					return map[string][]linear.IssueRef{
						string(stallKey): {{Key: blockerKey, StateType: stateType}},
					}, nil
				}
				f.watch = usecase.NewStallWatch(f.data)
				f.look(0)
				f.look(stallQuiet * 3)
				require.Empty(t, f.fakes.nudged)
				require.Empty(t, f.fakes.faults)
			})
		}
	})

	t.Run("closed blockers and agent items.json blocked state alone do not suppress nudges", func(t *testing.T) {
		t.Parallel()
		cases := map[string][]linear.IssueRef{
			"completed blocker": {{Key: blockerKey, StateType: linear.StateCompleted}},
			"canceled blocker":  {{Key: blockerKey, StateType: linear.StateCanceled}},
			"items.json only":   {},
		}
		for name, refs := range cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newStallFixture(t)
				f.fakes.runs[0].Phase = "planning"
				require.NoError(t, os.WriteFile(filepath.Join(f.base, "run", "items.json"), []byte(`{"state":"blocked"}`), 0o644))
				f.data.Blockers = func(_ context.Context, keys []string) (map[string][]linear.IssueRef, error) {
					return map[string][]linear.IssueRef{string(stallKey): refs}, nil
				}
				f.watch = usecase.NewStallWatch(f.data)
				f.look(0)
				f.look(stallQuiet)
				require.Equal(t, []domain.IssueKey{stallKey}, f.fakes.nudged)
			})
		}
	})

	t.Run("becoming blocked resolves an escalated fault and starts a fresh quiet window once unblocked", func(t *testing.T) {
		t.Parallel()
		f := newStallFixture(t)
		var refs []linear.IssueRef
		f.data.BlockerTTL = 5 * time.Minute
		f.data.Blockers = func(_ context.Context, keys []string) (map[string][]linear.IssueRef, error) {
			return map[string][]linear.IssueRef{string(stallKey): refs}, nil
		}
		f.watch = usecase.NewStallWatch(f.data)
		f.look(0)
		f.look(stallQuiet)
		f.look(5 * time.Minute)
		f.look(5 * time.Minute)
		require.Len(t, f.fakes.faults, 1)

		refs = []linear.IssueRef{{Key: blockerKey, StateType: "started"}}
		f.look(30 * time.Minute)
		require.Len(t, f.fakes.faults, 1, "an open blocker must stop the due reminder and reset fault state")
		require.Len(t, f.fakes.nudged, 2)

		refs = []linear.IssueRef{{Key: blockerKey, StateType: linear.StateCompleted}}
		f.look(5 * time.Minute)
		f.look(stallQuiet - time.Second)
		require.Len(t, f.fakes.nudged, 2)
		f.look(time.Second)
		require.Len(t, f.fakes.nudged, 3)
		require.Contains(t, f.fakes.lines[2], "health check 1")
		require.Len(t, f.fakes.faults, 1)
	})
}

func TestStallWatch_LinearBlockerCacheBatchesSkipsLocalWaitsAndRespectsTTLAndErrorGrace(t *testing.T) {
	// prevents per-tick Linear storms and false escalations during brief Linear outages while bounding stale grace
	t.Parallel()
	const (
		secondKey  domain.IssueKey = "ACM-10"
		waitingKey domain.IssueKey = "ACM-11"
		blockerKey                 = "ACM-163"
		defaultTTL                 = 5 * time.Minute
	)
	f := newStallFixture(t)
	second := f.fakes.runs[0]
	second.IssueKey = secondKey
	second.WorktreeBase = t.TempDir()
	waiting := f.fakes.runs[0]
	waiting.IssueKey = waitingKey
	waiting.Phase = "pr"
	waiting.WorktreeBase = t.TempDir()
	f.fakes.runs = append(f.fakes.runs, second, waiting)

	var calls [][]string
	var queryErr error
	f.data.Blockers = func(_ context.Context, keys []string) (map[string][]linear.IssueRef, error) {
		copied := append([]string(nil), keys...)
		calls = append(calls, copied)
		if queryErr != nil {
			return nil, queryErr
		}
		return map[string][]linear.IssueRef{
			string(stallKey):  {{Key: blockerKey, StateType: "started"}},
			string(secondKey): {{Key: blockerKey, StateType: "started"}},
		}, nil
	}
	f.watch = usecase.NewStallWatch(f.data)

	f.look(0)
	require.Len(t, calls, 1)
	require.ElementsMatch(t, []string{string(stallKey), string(secondKey)}, calls[0])

	f.look(defaultTTL - time.Second)
	require.Len(t, calls, 1, "cache must avoid querying Linear within BlockerTTL")
	require.Empty(t, f.fakes.nudged)

	queryErr = errors.New("linear timeout")
	f.look(time.Second)
	require.Len(t, calls, 2, "cache must refresh once BlockerTTL expires")
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.faults, "a Linear blocker error must retain cached waiting state within stale grace")

	f.look(defaultTTL - time.Second)
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.faults)

	f.look(time.Second)
	f.look(stallQuiet)
	require.ElementsMatch(t, []domain.IssueKey{stallKey, secondKey}, f.fakes.nudged, "stale grace must expire at 2 * BlockerTTL")
	require.Empty(t, f.fakes.faults)
}

func TestStallWatch_InvalidateBlockersForcesImmediateRequery(t *testing.T) {
	// prevents waiting up to BlockerTTL after autopilot relate adds a blocked-by relation
	t.Parallel()
	const blockerKey = "ACM-163"
	f := newStallFixture(t)
	var refs []linear.IssueRef
	queries := 0
	f.data.Blockers = func(_ context.Context, keys []string) (map[string][]linear.IssueRef, error) {
		queries++
		return map[string][]linear.IssueRef{string(stallKey): refs}, nil
	}
	f.watch = usecase.NewStallWatch(f.data)

	f.look(0)
	require.Equal(t, 1, queries)

	refs = []linear.IssueRef{{Key: blockerKey, StateType: "started"}}
	f.watch.InvalidateBlockers(stallKey)

	f.look(time.Minute)
	require.Equal(t, 2, queries)
	f.look(stallQuiet * 2)
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.faults)
}

func TestStallWatch_BlockedRunWithoutAskOrBlockerReEscalates(t *testing.T) {
	// prevents a loop-cap blocked run from sitting unhandled when the initial fault was missed
	t.Parallel()
	f := newStallFixture(t)
	f.fakes.runs[0].Phase = "blocked"
	f.fakes.runs[0].PreviousPhase = "implementing"

	f.look(0)
	require.Empty(t, f.fakes.faults)

	f.look(29 * time.Minute)
	require.Empty(t, f.fakes.faults)

	f.look(time.Minute)
	require.Len(t, f.fakes.faults, 1)
	require.Contains(t, f.fakes.faults[0], "autopilot fault ACM-9:")
	require.Contains(t, f.fakes.faults[0], "autopilot resume ACM-9")
	require.Empty(t, f.fakes.nudged)

	f.look(29 * time.Minute)
	require.Len(t, f.fakes.faults, 1)

	f.look(time.Minute)
	require.Len(t, f.fakes.faults, 2)

	t.Run("persisted UpdatedAt escalates on first scan after restart", func(t *testing.T) {
		r := newStallFixture(t)
		r.fakes.runs[0].Phase = "blocked"
		r.fakes.runs[0].PreviousPhase = "implementing"
		r.fakes.runs[0].UpdatedAt = r.now.Add(-2 * time.Hour)

		r.look(0)
		require.Len(t, r.fakes.faults, 1)
		require.Contains(t, r.fakes.faults[0], "autopilot resume ACM-9")
	})

	t.Run("exhausted resumes stay waiting without spamming faults", func(t *testing.T) {
		r := newStallFixture(t)
		r.fakes.runs[0].Phase = "blocked"
		r.fakes.runs[0].PreviousPhase = "implementing"
		r.fakes.runs[0].UpdatedAt = r.now.Add(-2 * time.Hour)
		r.fakes.loops = map[domain.IssueKey]map[domain.Loop]int{
			stallKey: {domain.LoopResume: 2},
		}

		r.look(0)
		r.look(time.Hour)
		require.Empty(t, r.fakes.faults)
		require.Empty(t, r.fakes.nudged)
	})
}

const stallHostRequest = "run ACM-9: add the Linear app to the project channel; needs the browser"

// stallHostWaits is a fake host-wait store with at most one open wait, keyed like the real one.
type stallHostWaits struct {
	mu        sync.Mutex
	wait      domain.HostWait
	open      bool
	escalated []domain.HostWait
	ended     []domain.IssueKey
}

func (h *stallHostWaits) record(request string, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wait = domain.HostWait{IssueKey: stallKey, Request: request, CreatedAt: at}
	h.open = true
}

func (h *stallHostWaits) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.open = false
}

func (h *stallHostWaits) escalations() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.escalated)
}

func (h *stallHostWaits) endedKeys() []domain.IssueKey {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]domain.IssueKey(nil), h.ended...)
}

func (h *stallHostWaits) FindOpen(_ context.Context, key domain.IssueKey) (domain.HostWait, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.open || key != h.wait.IssueKey {
		return domain.HostWait{}, fmt.Errorf("host wait of run %s: %w", key, domain.ErrNotFound)
	}
	return h.wait, nil
}

func (h *stallHostWaits) Escalate(_ context.Context, wait domain.HostWait, now time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.escalated = append(h.escalated, wait)
	if h.open && wait.IssueKey == h.wait.IssueKey && wait.CreatedAt.Equal(h.wait.CreatedAt) {
		h.wait.EscalatedAt = now
	}
	return nil
}

func (h *stallHostWaits) End(_ context.Context, key domain.IssueKey) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended = append(h.ended, key)
	if key == h.wait.IssueKey {
		h.open = false
	}
	return nil
}

func (f *stallFixture) hostWaits() *stallHostWaits {
	waits := &stallHostWaits{}
	f.data.HostWaits = waits
	f.watch = usecase.NewStallWatch(f.data)
	return waits
}

func TestStallWatch_AnOpenHostWaitIsAValidWait(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	waits.record(stallHostRequest, f.now)
	f.look(0)

	for range 5 {
		f.look(stallQuiet)
	}

	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.faults)
}

func TestStallWatch_AHostWaitHoldsNudgesUntilItsDayLimit(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	waits.record(stallHostRequest, f.now)
	f.look(0)

	for range 143 {
		f.look(stallQuiet)
	}

	require.Empty(t, f.fakes.nudged, "a host wait younger than 24 hours is a valid wait")
	require.Len(t, f.fakes.faults, 1, "only the one host-wait escalation reaches the control room")
	require.Contains(t, f.fakes.faults[0], stallHostRequest)
	require.Empty(t, waits.endedKeys())
}

func TestStallWatch_AHostWaitRecordedAfterAFaultStopsItsReminders(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	f.look(0)
	f.look(stallQuiet)
	f.look(5 * time.Minute)
	f.look(5 * time.Minute)
	require.Len(t, f.fakes.faults, 1)
	require.Len(t, f.fakes.nudged, 2)

	f.now = f.now.Add(30 * time.Minute)
	waits.record(stallHostRequest, f.now)
	f.look(0)
	f.look(50 * time.Minute)
	require.Len(t, f.fakes.faults, 1, "a host wait must stop the due fault reminder")
	require.Len(t, f.fakes.nudged, 2)

	waits.close()
	f.look(0)
	f.look(stallQuiet - time.Second)
	require.Len(t, f.fakes.nudged, 2)
	f.look(time.Second)
	require.Len(t, f.fakes.nudged, 3)
	require.Contains(t, f.fakes.lines[2], "health check 1")
	require.Len(t, f.fakes.faults, 1)
}

func TestStallWatch_AClosedHostWaitLeavesTheRunToTheNormalNudge(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	waits.record(stallHostRequest, f.now)
	f.look(0)
	f.look(30 * time.Minute)
	require.Empty(t, f.fakes.nudged)

	waits.close()
	f.look(0)
	f.look(stallQuiet - time.Second)
	require.Empty(t, f.fakes.nudged)
	f.look(time.Second)

	require.Equal(t, []domain.IssueKey{stallKey}, f.fakes.nudged)
	require.Contains(t, f.fakes.lines[0], "health check 1")
	require.Empty(t, f.fakes.faults)
}

func TestStallWatch_AHostWaitOpenForAnHourSendsOneControlRoomLine(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	waits.record(stallHostRequest, f.now)
	f.look(0)
	f.look(time.Hour - time.Minute)
	require.Empty(t, f.fakes.faults)

	f.look(time.Minute)
	require.Len(t, f.fakes.faults, 1)
	line := f.fakes.faults[0]
	require.Contains(t, line, string(stallKey))
	require.Contains(t, line, stallHostRequest)
	require.Contains(t, line, "1h0m")
	require.Contains(t, line, fmt.Sprintf("autopilot tell %s", stallKey))
	require.Equal(t, 1, waits.escalations())

	for range 6 {
		f.look(stallQuiet)
	}
	f.watch = usecase.NewStallWatch(f.data)
	for range 6 {
		f.look(stallQuiet)
	}

	require.Len(t, f.fakes.faults, 1, "the escalation is sent once, also after a service restart")
	require.Empty(t, f.fakes.nudged)
}

func TestStallWatch_AFailedHostWaitEscalationIsSentAgainOnTheNextScan(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	waits.record(stallHostRequest, f.now)
	f.look(0)
	f.fakes.faultErr = errors.New("control room unavailable")

	f.look(time.Hour)
	require.Len(t, f.fakes.faults, 1)
	require.Zero(t, waits.escalations(), "a line that did not go out is no escalation")

	f.fakes.faultErr = nil
	f.look(time.Minute)
	require.Len(t, f.fakes.faults, 2)
	require.Equal(t, 1, waits.escalations())
	f.look(stallQuiet)
	f.look(stallQuiet)
	require.Len(t, f.fakes.faults, 2)
	require.Empty(t, f.fakes.nudged)
}

func TestStallWatch_ANewHostRequestRestartsItsAgeAndItsOneEscalation(t *testing.T) {
	t.Parallel()
	const second = "run ACM-9: sign in to the tracker in the host browser"
	f := newStallFixture(t)
	waits := f.hostWaits()
	waits.record(stallHostRequest, f.now)
	f.look(0)
	f.look(time.Hour)
	require.Len(t, f.fakes.faults, 1)
	f.look(30 * time.Minute)

	waits.record(second, f.now)
	f.look(time.Hour - time.Minute)
	require.Len(t, f.fakes.faults, 1, "the new request starts a new hour")
	f.look(time.Minute)

	require.Len(t, f.fakes.faults, 2)
	require.Contains(t, f.fakes.faults[1], second)
	require.Empty(t, f.fakes.nudged)
}

func TestStallWatch_AHostWaitEndsAtItsDayLimitAndTheRunIsWatchedAsUsual(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	waits.record(stallHostRequest, f.now)
	f.look(0)
	f.look(24*time.Hour - time.Minute)
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, waits.endedKeys())

	f.look(time.Minute)
	require.Equal(t, []domain.IssueKey{stallKey}, waits.endedKeys())
	f.look(stallQuiet - time.Second)
	require.Empty(t, f.fakes.nudged)
	f.look(time.Second)

	require.Equal(t, []domain.IssueKey{stallKey}, f.fakes.nudged)
	require.Contains(t, f.fakes.lines[0], "health check 1")
}

func TestStallWatch_AHostWaitEscalatesAndEndsAlsoWhileAnotherWaitApplies(t *testing.T) {
	// fails when the host-wait check runs after the other waits, so a paused run keeps a stale host wait forever
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	f.fakes.runs[0].Pause = domain.PauseLane
	waits.record(stallHostRequest, f.now)
	f.look(0)

	f.look(time.Hour)
	require.Len(t, f.fakes.faults, 1)
	require.Contains(t, f.fakes.faults[0], stallHostRequest)
	f.look(23 * time.Hour)

	require.Equal(t, []domain.IssueKey{stallKey}, waits.endedKeys())
	require.Empty(t, f.fakes.nudged)
}

type failingHostWaits struct {
	wait    domain.HostWait
	findErr error
	endErr  error
}

func (h failingHostWaits) FindOpen(context.Context, domain.IssueKey) (domain.HostWait, error) {
	return h.wait, h.findErr
}
func (failingHostWaits) Escalate(context.Context, domain.HostWait, time.Time) error { return nil }
func (h failingHostWaits) End(context.Context, domain.IssueKey) error               { return h.endErr }

func TestStallWatch_AnUnreadableHostWaitIsAFailedCheckNotAWait(t *testing.T) {
	// fails when a broken host-wait store counts as a valid wait and hides a stalled run
	t.Parallel()
	f := newStallFixture(t)
	f.data.HostWaits = failingHostWaits{findErr: errors.New("database is locked")}
	f.watch = usecase.NewStallWatch(f.data)
	f.look(0)

	f.look(stallQuiet)

	require.Len(t, f.fakes.faults, 1)
	require.Contains(t, f.fakes.faults[0], "health checks keep failing")
}

func TestStallWatch_AHostWaitThatCannotEndAtItsLimitIsAFailedCheck(t *testing.T) {
	// fails when a host wait that the store cannot end still counts as a wait and hides the run after 24 hours
	t.Parallel()
	f := newStallFixture(t)
	f.data.HostWaits = failingHostWaits{
		wait:   domain.HostWait{IssueKey: stallKey, Request: stallHostRequest, CreatedAt: f.now.Add(-25 * time.Hour), EscalatedAt: f.now.Add(-24 * time.Hour)},
		endErr: errors.New("database is locked"),
	}
	f.watch = usecase.NewStallWatch(f.data)
	f.look(0)

	f.look(stallQuiet)

	require.Len(t, f.fakes.faults, 1)
	require.Contains(t, f.fakes.faults[0], "health checks keep failing")
	require.Empty(t, f.fakes.nudged)
}

func TestStallWatch_AnEndedRunGetsNoHostWaitLine(t *testing.T) {
	// fails when the host wait that an ended run leaves in the store still sends its escalation line
	t.Parallel()
	f := newStallFixture(t)
	waits := f.hostWaits()
	f.fakes.runs[0].EndedAt = f.now
	waits.record(stallHostRequest, f.now.Add(-2*time.Hour))
	f.look(0)

	f.look(time.Hour)

	require.Empty(t, f.fakes.faults)
	require.Zero(t, waits.escalations())
	require.Empty(t, f.fakes.nudged)
}

const (
	stallCommand    = 1 << 30
	stallOtherKey   domain.IssueKey = "ACM-10"
	stallStrongRate = 2 * time.Second
)

type stallCommands struct {
	mu      sync.Mutex
	dirs    map[string][]int
	cpu     map[int]time.Duration
	listErr error
	cpuErr  error
}

func newStallCommands(dir string) *stallCommands {
	return &stallCommands{dirs: map[string][]int{dir: {stallCommand}}, cpu: map[int]time.Duration{stallCommand: time.Minute}}
}

func (c *stallCommands) Execution(_ context.Context, dir string) ([]int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.listErr != nil {
		return nil, c.listErr
	}
	return slices.Clone(c.dirs[dir]), nil
}

func (c *stallCommands) CPUTimes(_ context.Context, pids []int) (map[int]time.Duration, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cpuErr != nil {
		return nil, c.cpuErr
	}
	times := map[int]time.Duration{}
	for _, pid := range pids {
		if used, ok := c.cpu[pid]; ok {
			times[pid] = used
		}
	}
	return times, nil
}

func (c *stallCommands) grow(pid int, used time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cpu[pid] += used
}

func (c *stallCommands) replace(dir string, pid int, used time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dirs[dir] = []int{pid}
	c.cpu[pid] = used
}

func (c *stallCommands) fail(listErr, cpuErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listErr, c.cpuErr = listErr, cpuErr
}

func watchStallCommands(f *stallFixture, processes usecase.IStallProcesses) {
	f.data.Processes = processes
	f.watch = usecase.NewStallWatch(f.data)
}

func addStallRun(f *stallFixture, key domain.IssueKey) string {
	run := f.fakes.runs[0]
	run.IssueKey = key
	run.WorktreeBase = f.t.TempDir()
	f.fakes.runs = append(f.fakes.runs, run)
	return run.WorktreeBase
}

func busyStallProgress(context.Context, domain.Run) (transcript.Progress, error) {
	return transcript.Progress{Busy: true}, nil
}

func TestStallWatch_GrowingCPUOfARunCommandIsProgress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		progress func(context.Context, domain.Run) (transcript.Progress, error)
	}{
		{name: "no shell record"},
		{name: "busy shell record", progress: busyStallProgress},
		{name: "native store unavailable", progress: func(context.Context, domain.Run) (transcript.Progress, error) {
			return transcript.Progress{}, errors.New("native store unavailable")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			if c.progress != nil {
				f.data.Progress = c.progress
			}
			commands := newStallCommands(f.base)
			watchStallCommands(f, commands)
			f.look(0)

			for range 60 {
				commands.grow(stallCommand, stallStrongRate)
				f.look(time.Minute)
			}

			require.Empty(t, f.fakes.nudged, "a command with growing cpu time is progress")
			require.Empty(t, f.fakes.faults, "a command with growing cpu time must not escalate")
		})
	}
}

func TestStallWatch_OnlyCPUGrowthOfTheSameProcessCountsAsProgress(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	commands := newStallCommands(f.base)
	watchStallCommands(f, commands)
	f.look(0)
	for range 15 {
		commands.grow(stallCommand, stallStrongRate)
		f.look(time.Minute)
	}
	require.Empty(t, f.fakes.nudged)

	for n := range stallQuiet / time.Minute {
		commands.replace(f.base, stallCommand+1+int(n), time.Hour)
		f.look(time.Minute)
	}

	require.Len(t, f.fakes.nudged, 1, "the cpu total of a process unseen at the last scan is no growth")
	require.Contains(t, f.fakes.lines[0], "health check 1")
}

func TestStallWatch_NonGrowingCommandWithABusyShellRecordKeepsTheLivenessAudit(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"blocked command", "exited command"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			f.data.Progress = busyStallProgress
			other := addStallRun(f, stallOtherKey)
			commands := newStallCommands(other)
			if state == "blocked command" {
				commands.replace(f.base, stallCommand+1, time.Minute)
			}
			watchStallCommands(f, commands)
			f.look(0)

			for range 24 {
				commands.grow(stallCommand, 5*stallStrongRate)
				f.look(5 * time.Minute)
			}

			require.Len(t, f.fakes.faults, 4, "a command without cpu growth keeps the audit and its 30-minute reminders")
			for _, fault := range f.fakes.faults {
				require.Contains(t, fault, "autopilot fault ACM-9:")
				require.Contains(t, fault, "read-only liveness audit")
			}
			require.Empty(t, f.fakes.nudged)
			require.Empty(t, f.fakes.killed)
			require.Empty(t, f.fakes.unstuck)
		})
	}
}

func TestStallWatch_QuietWindowStartsAtTheLastCPUGrowth(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		progress func(context.Context, domain.Run) (transcript.Progress, error)
		quiet    time.Duration
	}{
		{name: "no shell record", quiet: stallQuiet},
		{name: "busy shell record", progress: busyStallProgress, quiet: 30 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			if c.progress != nil {
				f.data.Progress = c.progress
			}
			commands := newStallCommands(f.base)
			watchStallCommands(f, commands)
			f.look(0)
			for range 40 {
				commands.grow(stallCommand, stallStrongRate)
				f.look(time.Minute)
			}
			require.Empty(t, f.fakes.nudged)
			require.Empty(t, f.fakes.faults)

			f.look(c.quiet - time.Second)
			require.Empty(t, f.fakes.nudged, "the quiet window starts at the last cpu growth")
			require.Empty(t, f.fakes.faults, "the quiet window starts at the last cpu growth")
			f.look(time.Second)

			if c.progress == nil {
				require.Len(t, f.fakes.nudged, 1)
				require.Contains(t, f.fakes.lines[0], "health check 1")
				require.Empty(t, f.fakes.faults)
			} else {
				require.Empty(t, f.fakes.nudged)
				require.Len(t, f.fakes.faults, 1)
				require.Contains(t, f.fakes.faults[0], "read-only liveness audit")
			}
		})
	}
}

func TestStallWatch_CPUGrowthAtTheFloorIsProgress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		step   time.Duration
		growth time.Duration
	}{
		{name: "one second each minute", step: time.Minute, growth: time.Second},
		{name: "five seconds across a late five-minute scan", step: 5 * time.Minute, growth: 5 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			commands := newStallCommands(f.base)
			watchStallCommands(f, commands)
			f.look(0)

			for range time.Hour / c.step {
				commands.grow(stallCommand, c.growth)
				f.look(c.step)
			}

			require.Empty(t, f.fakes.nudged, "one cpu-second per minute is progress")
			require.Empty(t, f.fakes.faults)
		})
	}
}

func TestStallWatch_CPUGrowthBelowTheFloorIsNoProgress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		step   time.Duration
		growth time.Duration
	}{
		{name: "half a second each minute", step: time.Minute, growth: 500 * time.Millisecond},
		{name: "four seconds across a late five-minute scan", step: 5 * time.Minute, growth: 4 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			commands := newStallCommands(f.base)
			watchStallCommands(f, commands)
			f.look(0)
			for range 15 {
				commands.grow(stallCommand, stallStrongRate)
				f.look(time.Minute)
			}
			require.Empty(t, f.fakes.nudged)

			for range 30 * time.Minute / c.step {
				commands.grow(stallCommand, c.growth)
				f.look(c.step)
			}

			require.Len(t, f.fakes.nudged, 2, "cpu growth below the floor is no progress")
			require.Len(t, f.fakes.faults, 1)
			require.Contains(t, f.fakes.faults[0], "no meaningful work after 2 health nudges")
		})
	}
}

func TestStallWatch_CPUGrowthAfterANudgeOrFaultConfirmsRecovery(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		nudges int
		faults int
	}{
		{name: "after a nudge", nudges: 1},
		{name: "after a fault", nudges: 2, faults: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			commands := newStallCommands(f.base)
			watchStallCommands(f, commands)
			f.look(0)
			f.look(stallQuiet)
			if c.faults > 0 {
				f.look(5 * time.Minute)
				f.look(5 * time.Minute)
			}
			require.Len(t, f.fakes.nudged, c.nudges)
			require.Len(t, f.fakes.faults, c.faults)

			for range 60 {
				commands.grow(stallCommand, stallStrongRate)
				f.look(time.Minute)
			}
			require.Len(t, f.fakes.nudged, c.nudges, "growing cpu time must stop further nudges")
			require.Len(t, f.fakes.faults, c.faults, "growing cpu time must stop fault reminders")

			f.look(stallQuiet)

			require.Len(t, f.fakes.nudged, c.nudges+1)
			require.Contains(t, f.fakes.lines[c.nudges], "health check 1", "cpu growth resets the nudge count")
			require.Len(t, f.fakes.faults, c.faults)
		})
	}
}

func TestStallWatch_FailedProcessReadsAreNoProgressAndNoFailedCheck(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		listErr error
		cpuErr  error
	}{
		{name: "process list fails", listErr: errors.New("process list unavailable")},
		{name: "cpu read fails", cpuErr: errors.New("cpu time unavailable")},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			commands := newStallCommands(f.base)
			watchStallCommands(f, commands)
			f.look(0)
			for range 15 {
				commands.grow(stallCommand, stallStrongRate)
				f.look(time.Minute)
			}
			require.Empty(t, f.fakes.nudged)

			commands.fail(c.listErr, c.cpuErr)
			for range 20 {
				commands.grow(stallCommand, stallStrongRate)
				f.look(time.Minute)
			}

			require.Len(t, f.fakes.nudged, 2, "a failed process read is no progress")
			require.Contains(t, f.fakes.lines[0], "health check 1")
			require.Len(t, f.fakes.faults, 1)
			require.Contains(t, f.fakes.faults[0], "no meaningful work after 2 health nudges", "a failed process read must not fail the health check")
		})
	}
}

type stallRefusals struct {
	mu    sync.Mutex
	notes map[domain.IssueKey]time.Time
}

func (r *stallRefusals) PausedAnswers() map[domain.IssueKey]time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	notes := make(map[domain.IssueKey]time.Time, len(r.notes))
	for key, at := range r.notes {
		notes[key] = at
	}
	return notes
}

func (r *stallRefusals) ForgetPausedAnswer(key domain.IssueKey, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if noted, ok := r.notes[key]; ok && !noted.After(at) {
		delete(r.notes, key)
	}
}

func (r *stallRefusals) note(key domain.IssueKey, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes[key] = at
}

type stallWaker struct {
	mu    sync.Mutex
	lines []string
	tries []time.Duration
	err   error
}

func (w *stallWaker) Deliver(ctx context.Context, key domain.IssueKey, line string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	left := time.Duration(0)
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	w.tries = append(w.tries, left)
	if w.err != nil {
		return w.err
	}
	w.lines = append(w.lines, fmt.Sprintf("%s: %s", key, line))
	return nil
}

func (w *stallWaker) delivered() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.lines)
}

func (w *stallWaker) timeLeftAtEachTry() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.tries)
}

func (w *stallWaker) fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.err = err
}

func stallResumeLine(key domain.IssueKey) string {
	return fmt.Sprintf("%s: autopilot resumed %s: continue the run", key, key)
}

const stallAuditAge = 30 * time.Minute

func watchStallRefusals(f *stallFixture) (*stallRefusals, *stallWaker) {
	refusals := &stallRefusals{notes: map[domain.IssueKey]time.Time{}}
	waker := &stallWaker{}
	f.data.Refusals, f.data.Waker = refusals, waker
	f.watch = usecase.NewStallWatch(f.data)
	return refusals, waker
}

// fails when a run whose gate got exit 76 with no pause on its row only gets nudges and liveness audits (TECH-262)
func TestStallWatch_ARunStrandedByExit76GetsOneResumeLineInsteadOfANudgeOrAudit(t *testing.T) {
	t.Parallel()
	for name, progress := range map[string]func(context.Context, domain.Run) (transcript.Progress, error){
		"idle session":              nil,
		"busy native shell records": busyStallProgress,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			if progress != nil {
				f.data.Progress = progress
			}
			refusals, waker := watchStallRefusals(f)
			refusals.note(stallKey, f.now)
			f.look(0)

			f.look(stallAuditAge)

			require.Equal(t, []string{stallResumeLine(stallKey)}, waker.delivered())
			require.Empty(t, f.fakes.nudged)
			require.Empty(t, f.fakes.faults)
			require.Empty(t, refusals.PausedAnswers())
			f.look(stallAuditAge)
			require.Equal(t, []string{stallResumeLine(stallKey)}, waker.delivered(), "one resume line per refusal")
		})
	}
}

func TestStallWatch_ALaterExit76OfTheSameRunGetsItsOwnResumeLine(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	refusals, waker := watchStallRefusals(f)
	refusals.note(stallKey, f.now)
	f.look(0)
	f.look(stallQuiet)
	require.Equal(t, []string{stallResumeLine(stallKey)}, waker.delivered())

	refusals.note(stallKey, f.now)
	f.look(stallQuiet)

	require.Equal(t, []string{stallResumeLine(stallKey), stallResumeLine(stallKey)}, waker.delivered())
	require.Empty(t, f.fakes.nudged)
}

func TestStallWatch_AFailedResumeLineIsSentAgainOnTheNextScan(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	refusals, waker := watchStallRefusals(f)
	at := f.now
	refusals.note(stallKey, at)
	waker.fail(errors.New("cannot start the session again"))
	f.look(0)
	f.look(stallQuiet)
	require.Equal(t, map[domain.IssueKey]time.Time{stallKey: at}, refusals.PausedAnswers(), "a lost line keeps the note")

	waker.fail(nil)
	f.look(f.data.Recovery)

	require.Equal(t, []string{stallResumeLine(stallKey)}, waker.delivered())
	require.Empty(t, refusals.PausedAnswers())
}

// fails when a failed resume line is tried again on every scan or on the short check context (TECH-266 B1)
func TestStallWatch_AFailedResumeLineWaitsForTheRecoveryCooldown(t *testing.T) {
	t.Parallel()
	const checkTimeout = 15 * time.Second
	f := newStallFixture(t)
	f.data.CheckTimeout = checkTimeout
	refusals, waker := watchStallRefusals(f)
	at := f.now
	refusals.note(stallKey, at)
	waker.fail(errors.New("cannot start the session again"))
	f.look(0)
	f.look(stallQuiet)
	tries := waker.timeLeftAtEachTry()
	require.Len(t, tries, 1)
	require.Greater(t, tries[0], checkTimeout, "a resume line can start the session again: it gets more time than a check")

	f.look(time.Minute)
	f.look(f.data.Recovery - 2*time.Minute)

	require.Len(t, waker.timeLeftAtEachTry(), 1, "no new try inside the recovery cooldown")
	require.Empty(t, f.fakes.nudged)
	require.Empty(t, f.fakes.faults)
	require.Equal(t, map[domain.IssueKey]time.Time{stallKey: at}, refusals.PausedAnswers())
}

func TestStallWatch_OnlyTheRunStrandedByExit76GetsTheResumeLine(t *testing.T) {
	t.Parallel()
	const otherKey domain.IssueKey = "ACM-10"
	cases := map[string]func(f *stallFixture, refusals *stallRefusals, otherBase string){
		"it is paused": func(f *stallFixture, refusals *stallRefusals, _ string) {
			f.fakes.runs[1].Pause = domain.PauseLane
			refusals.note(otherKey, f.now)
		},
		"its step runs": func(f *stallFixture, refusals *stallRefusals, _ string) {
			f.fakes.running = []domain.IssueKey{otherKey}
			refusals.note(otherKey, f.now)
		},
		"it made progress inside the quiet window": func(f *stallFixture, refusals *stallRefusals, otherBase string) {
			refusals.note(otherKey, f.now)
			f.touch(filepath.Join(otherBase, "repo", "source.go"))
		},
		"its last answer was no exit 76": func(*stallFixture, *stallRefusals, string) {},
	}
	for name, other := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newStallFixture(t)
			otherBase := addStallRun(f, otherKey)
			refusals, waker := watchStallRefusals(f)
			refusals.note(stallKey, f.now)
			f.look(0)
			f.look(stallQuiet / 2)
			other(f, refusals, otherBase)

			f.look(stallQuiet / 2)

			require.Equal(t, []string{stallResumeLine(stallKey)}, waker.delivered())
		})
	}
}

const (
	StalePausedAnswer = "run ACM-11 is paused: the device is short of memory or CPU"
	FreshPausedAnswer = "run ACM-11 waits: the QA lane is busy"
)

var PausedAnswerAt = time.Date(2026, 12, 29, 17, 59, 17, 0, time.UTC)

type AnsweredSteps struct {
	context.Context
	done   chan struct{}
	stored chan struct{}
}

func NewAnsweredSteps() *AnsweredSteps {
	return &AnsweredSteps{Context: context.Background(), done: make(chan struct{}), stored: make(chan struct{}, 8)}
}

func (a *AnsweredSteps) Done() <-chan struct{} { return a.done }

func (a *AnsweredSteps) AfterFunc(func()) func() bool {
	return func() bool {
		a.stored <- struct{}{}
		return true
	}
}

type PausedOnceStep struct {
	starts atomic.Int32
	stop   chan struct{}
	rerun  socket.Response
}

func NewPausedOnceStep(rerun socket.Response) *PausedOnceStep {
	return &PausedOnceStep{stop: make(chan struct{}), rerun: rerun}
}

func (s *PausedOnceStep) Starts() int32 { return s.starts.Load() }

func (s *PausedOnceStep) Handle(context.Context, socket.Request) socket.Response {
	if s.starts.Add(1) == 1 {
		<-s.stop
		return socket.Response{Code: socket.CodePaused, Error: StalePausedAnswer}
	}
	return s.rerun
}

func StorePausedAnswer(t *testing.T, service *AnsweredSteps, handler socket.HandlerFunc, step *PausedOnceStep, req socket.Request) {
	session, leave := context.WithCancel(context.Background())
	left := make(chan socket.Response, 1)
	go func() { left <- handler(session, req) }()
	require.Eventually(t, func() bool { return step.Starts() == 1 }, 5*time.Second, 10*time.Millisecond)
	leave()
	require.Equal(t, socket.CodeError, (<-left).Code)
	close(step.stop)
	select {
	case <-service.stored:
	case <-time.After(5 * time.Second):
		t.Fatal("the stopped step stored no answer")
	}
}

const ownerStoppedVerdict = "PASS for widgets-app at abc1234"

type ownerStoppedStep struct {
	starts  atomic.Int32
	started chan struct{}
}

func (g *ownerStoppedStep) handle(ctx context.Context, _ socket.Request) socket.Response {
	if g.starts.Add(1) == 1 {
		close(g.started)
		<-ctx.Done()
		return socket.Response{Code: socket.CodeError, Error: "gate stopped"}
	}
	return socket.Response{Output: ownerStoppedVerdict}
}

func (s *ResourceTestSuite) stepStoppedByOwnersTest(verb string, key domain.IssueKey) (socket.HandlerFunc, socket.Request) {
	service := NewAnsweredSteps()
	step := &ownerStoppedStep{started: make(chan struct{})}
	handler := socket.NewDetached(service, s.runs, time.Hour).Wrap(s.lane(step.handle))
	req := socket.Request{Verb: verb, Key: string(key), Repo: widgetsRepo, SHA: "abc1234"}
	session, leave := context.WithCancel(s.Ctx)
	left := make(chan socket.Response, 1)
	go func() { left <- handler(session, req) }()
	select {
	case <-step.started:
	case resp := <-left:
		s.FailNow("the step did not start", resp.Error)
	}
	leave()
	s.Require().Equal(socket.CodeError, (<-left).Code)
	s.device.sample = midDevice
	s.tests.set(true)
	s.Require().NoError(s.watch.ForTest(s.Ctx))
	select {
	case <-service.stored:
	case <-time.After(5 * time.Second):
		s.FailNow("the stopped step stored no answer")
	}
	s.Require().Equal(domain.PauseTest, s.pauses()[key])
	return handler, req
}

func (s *ResourceTestSuite) requireDecidedAgain(key domain.IssueKey, resp socket.Response) {
	run, err := s.runs.FindByKey(s.Ctx, key)
	s.Require().NoError(err)
	if resp.Code == socket.CodePaused {
		s.NotEqual(domain.PauseNone, run.Pause, "an exit 76 needs a pause that the service resumes: %s", resp.Error)
		s.True(run.PauseHit, "an exit 76 needs the step-refused mark that sends the resume line")
		return
	}
	s.Equal(socket.CodeOK, resp.Code, resp.Error)
	s.Equal(ownerStoppedVerdict, resp.Output)
}

func (s *ResourceTestSuite) requireEveryRunResumedOrPausedAndMarked() {
	for key, pause := range s.pauses() {
		run, err := s.runs.FindByKey(s.Ctx, key)
		s.Require().NoError(err)
		if !slices.Contains(s.waker.lines, fmt.Sprintf("%s: autopilot resumed %s: continue the run", key, key)) {
			s.NotEqual(domain.PauseNone, pause, "run %s got no resume line and no pause", key)
			s.True(run.PauseHit, "run %s got no resume line and no step-refused mark", key)
		}
	}
}
