package tests

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	stallKey     domain.IssueKey = "ACM-9"
	stallChannel                 = "C1"
	stallQuiet                   = 30 * time.Minute
	stallSession                 = "S1"
	stallAgent                   = "agent-1"
)

// stallFakes are the fakes the stall watch reads and acts on.
type stallFakes struct {
	mu       sync.Mutex
	runs     []domain.Run
	text     string
	cpu      time.Duration
	running  []domain.IssueKey
	askOpen  bool
	killed   []int
	unstuck  []domain.IssueKey
	stuckWhy []string
	tools    []int
}

func (f *stallFakes) ListActive(context.Context) ([]domain.Run, error) { return f.runs, nil }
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

type stallFixture struct {
	t        *testing.T
	fakes    *stallFakes
	base     string
	projects string
	now      time.Time
	watch    *usecase.StallWatch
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
	f.watch = usecase.NewStallWatch(usecase.StallWatchData{
		Runs: f.fakes, Sessions: f.fakes, Processes: f.fakes, Steps: f.fakes, Asks: f.fakes, Starter: f.fakes,
		ClaudeProjects: f.projects,
		Products:       map[string]config.Project{stallChannel: {SlackChannel: "widgets"}},
		Tick:           time.Minute, Quiet: stallQuiet, CPUBudget: 30 * time.Second, MaxRestarts: 2,
		Now: func() time.Time { return f.now },
	})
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

func TestStallWatch_ARunWithNoProgressStartsAgainAndItsProcessesEnd(t *testing.T) {
	f := newStallFixture(t)
	f.fakes.tools = []int{12}
	f.look(0)

	f.look(stallQuiet - time.Minute)
	require.Empty(t, f.fakes.unstuck, "not quiet long enough yet")
	f.look(time.Minute)

	require.Equal(t, []domain.IssueKey{stallKey}, f.fakes.unstuck)
	require.Equal(t, []int{11}, f.fakes.killed, "a detached tool stays")
}

func TestStallWatch_NewDigitsOnTheScreenAreNoProgress(t *testing.T) {
	f := newStallFixture(t)
	f.look(0)
	f.fakes.text = "✻ Working… (48s · 9.9k tokens)\n❯ \n Main · Opus 5.5 · 31% · cpu 71%"

	f.look(stallQuiet)

	require.Equal(t, []domain.IssueKey{stallKey}, f.fakes.unstuck)
}

func TestStallWatch_EachKindOfProgressKeepsTheSession(t *testing.T) {
	cases := map[string]func(f *stallFixture){
		"new words on the screen": func(f *stallFixture) { f.fakes.text = "✶ Reading the gate report…" },
		"a changed file":          func(f *stallFixture) { f.touch(filepath.Join(f.base, "run", "builder-2.md")) },
		"a grown transcript": func(f *stallFixture) {
			f.touch(filepath.Join(f.projects, "-runs-ACM-9", stallAgent, "subagents", "agent-a1.jsonl"))
		},
		"cpu time": func(f *stallFixture) { f.fakes.cpu += time.Minute },
	}
	for name, progress := range cases {
		t.Run(name, func(t *testing.T) {
			f := newStallFixture(t)
			f.look(0)

			f.look(stallQuiet / 2)
			progress(f)
			f.look(stallQuiet / 2)
			f.look(stallQuiet/2 + time.Minute)

			require.Empty(t, f.fakes.unstuck)
		})
	}
}

func TestStallWatch_ARunThatWaitsByDesignNeverStartsAgain(t *testing.T) {
	cases := map[string]func(f *stallFixture){
		"its PR waits for the owner": func(f *stallFixture) { f.fakes.runs[0].Phase = "pr" },
		"it is paused":               func(f *stallFixture) { f.fakes.runs[0].Pause = domain.PauseLane },
		"its gate runs":              func(f *stallFixture) { f.fakes.running = []domain.IssueKey{stallKey} },
		"it asked the owner":         func(f *stallFixture) { f.fakes.askOpen = true },
	}
	for name, wait := range cases {
		t.Run(name, func(t *testing.T) {
			f := newStallFixture(t)
			wait(f)
			f.look(0)

			f.look(stallQuiet * 3)

			require.Empty(t, f.fakes.unstuck)
		})
	}
}

func TestStallWatch_AfterTheRestartsTheOwnerIsAskedOnce(t *testing.T) {
	f := newStallFixture(t)
	f.look(0)

	for range 4 {
		f.look(stallQuiet)
		f.look(time.Minute) // the new session is the next look's start
	}

	require.Equal(t, []domain.IssueKey{stallKey, stallKey}, f.fakes.unstuck)
	require.Len(t, f.fakes.stuckWhy, 1)
	require.Contains(t, f.fakes.stuckWhy[0], "after 2 restarts")
}
