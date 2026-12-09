package usecase

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

// heavyFolders are skipped when the stall watch looks for changed files: they are big, and a change in them alone is
// a build or an install, which also shows as cpu time.
var heavyFolders = []string{".git", "node_modules", ".venv", "venv", "vendor", "target", "build", "dist", "__pycache__", ".gradle", ".cache"}

// stallFileLimit bounds the files one look reads in a run base.
const stallFileLimit = 50000

// IStallRuns lists the runs the stall watch looks at.
type IStallRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
}

// IStallSessions reads the screen of a run session.
type IStallSessions interface {
	Text(ctx context.Context, sessionID string) (string, error)
}

// IStallProcesses finds the processes of a run, their cpu time and its detached tools, and ends them.
type IStallProcesses interface {
	Under(ctx context.Context, dir string) ([]int, error)
	Tools(ctx context.Context, dir string) ([]int, error)
	CPUTime(ctx context.Context, pids []int) (time.Duration, error)
	Kill(pids []int) error
}

// IStallSteps names the runs whose red proof or gate runs now.
type IStallSteps interface {
	Running() []domain.IssueKey
}

// IStallAsks finds the open question of a run to the owner.
type IStallAsks interface {
	FindOpen(ctx context.Context, key domain.IssueKey) (domain.Ask, error)
}

// IUnsticker starts a stalled run session again, or asks the owner for help with it.
type IUnsticker interface {
	Unstick(ctx context.Context, run domain.Run, product config.Project) error
	Stuck(ctx context.Context, run domain.Run, cause string)
}

type StallWatchData struct {
	Runs      IStallRuns
	Sessions  IStallSessions
	Processes IStallProcesses
	Steps     IStallSteps
	Asks      IStallAsks
	Starter   IUnsticker
	// ClaudeProjects is the folder of the Claude Code transcripts: a transcript that grows is progress, also of a
	// subagent; empty in OpenCode.
	ClaudeProjects string
	// Products maps a Slack channel id to its project.
	Products map[string]config.Project
	// Tick is the pause between two looks at the runs.
	Tick time.Duration
	// Quiet is how long a run may show no progress before its session starts again.
	Quiet time.Duration
	// CPUBudget is the cpu time that the processes of a run use in Quiet at least while they work.
	CPUBudget time.Duration
	// MaxRestarts is how many times in a row a run starts again with no progress before the owner is asked.
	MaxRestarts int
	Now         func() time.Time
	// Sleep pauses between two looks; it returns the context's error when the context ends.
	Sleep func(ctx context.Context, d time.Duration) error
}

// StallWatch starts a run session again when its run makes no progress: its screen, the files in its run base, its
// Claude Code transcripts and the cpu time of its processes all stay the same for Quiet. A run that waits by design (for a person, for the QA
// lane, or for its own red proof or gate) is never stalled.
type StallWatch struct {
	d    StallWatchData
	seen map[domain.IssueKey]*stallState
}

// stallState is what the last look saw of a run, and since when it has not changed.
type stallState struct {
	screen   [sha256.Size]byte
	files    time.Time
	cpu      time.Duration
	since    time.Time
	restarts int
	gaveUp   bool
	// restarted is set by a restart: the next look takes the new session as its start, not as progress
	restarted bool
}

func NewStallWatch(d StallWatchData) *StallWatch {
	return &StallWatch{d: d, seen: map[domain.IssueKey]*stallState{}}
}

// Run looks at the runs every tick until the context ends; it returns the context's error then.
func (w *StallWatch) Run(ctx context.Context) error {
	for {
		if err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("stall watch failed")
		}
		if err := w.d.Sleep(ctx, w.d.Tick); err != nil {
			return err
		}
	}
}

// Tick looks at every working run once. A run that fails to read does not stop the others.
func (w *StallWatch) Tick(ctx context.Context) error {
	runs, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot list the runs: %w", err)
	}
	running := w.d.Steps.Running()
	now := w.d.Now()
	watched := map[domain.IssueKey]bool{}
	for _, run := range runs {
		waits, err := w.waits(ctx, run, running)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot tell whether run %s waits", run.IssueKey)
			continue
		}
		if waits {
			continue
		}
		watched[run.IssueKey] = true
		if err := w.look(ctx, run, now); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot watch the progress of run %s", run.IssueKey)
		}
	}
	for key := range w.seen {
		if !watched[key] {
			delete(w.seen, key)
		}
	}
	return nil
}

// waits says whether the run waits by design: for a person, for a pause to end, or for its own red proof or gate.
func (w *StallWatch) waits(ctx context.Context, run domain.Run, running []domain.IssueKey) (bool, error) {
	if run.SessionID == "" || run.WorktreeBase == "" || slices.Contains(idlePhases, run.Phase) ||
		run.Pause != domain.PauseNone || slices.Contains(running, run.IssueKey) {
		return true, nil
	}
	_, err := w.d.Asks.FindOpen(ctx, run.IssueKey)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, domain.ErrNotFound):
		return false, nil
	}
	return false, fmt.Errorf("cannot find the open question of run %s: %w", run.IssueKey, err)
}

// look compares the run with the last look, and starts its session again when it made no progress for Quiet.
func (w *StallWatch) look(ctx context.Context, run domain.Run, now time.Time) error {
	text, err := w.d.Sessions.Text(ctx, run.SessionID)
	if err != nil {
		return fmt.Errorf("cannot read session %s: %w", run.SessionID, err)
	}
	pids, err := w.d.Processes.Under(ctx, run.WorktreeBase)
	if err != nil {
		return fmt.Errorf("cannot find the processes: %w", err)
	}
	cpu, err := w.d.Processes.CPUTime(ctx, pids)
	if err != nil {
		return fmt.Errorf("cannot read the cpu time: %w", err)
	}
	screen := screenPrint(text)
	files, err := newestFile(run.WorktreeBase)
	if err != nil {
		return fmt.Errorf("cannot read the files of the run base: %w", err)
	}
	if talk := w.newestTranscript(ctx, run.AgentSession); talk.After(files) {
		files = talk
	}
	last, ok := w.seen[run.IssueKey]
	if !ok {
		w.seen[run.IssueKey] = &stallState{screen: screen, files: files, cpu: cpu, since: now}
		return nil
	}
	if last.restarted {
		*last = stallState{screen: screen, files: files, cpu: cpu, since: last.since, restarts: last.restarts}
		return nil
	}
	// the cpu time counts from the start of the quiet span, so slow steady work adds up; a restart lowers it
	if screen != last.screen || files.After(last.files) || cpu < last.cpu || cpu-last.cpu >= w.d.CPUBudget {
		*last = stallState{screen: screen, files: files, cpu: cpu, since: now}
		return nil
	}
	if now.Sub(last.since) < w.d.Quiet || last.gaveUp {
		return nil
	}
	quiet := now.Sub(last.since).Round(time.Minute)
	if last.restarts >= w.d.MaxRestarts {
		last.gaveUp = true
		log.Warn().Ctx(ctx).Msgf("run %s made no progress for %s after %d restarts: the owner is asked", run.IssueKey, quiet, last.restarts)
		w.d.Starter.Stuck(ctx, run, fmt.Sprintf("its session made no progress for %s, also after %d restarts", quiet, last.restarts))
		return nil
	}
	product, ok := w.d.Products[run.ChannelID]
	if !ok {
		return fmt.Errorf("channel %s is not served", run.ChannelID)
	}
	log.Warn().Ctx(ctx).Msgf("run %s made no progress for %s: its session starts again", run.IssueKey, quiet)
	w.endProcesses(ctx, run, pids)
	if err := w.d.Starter.Unstick(ctx, run, product); err != nil {
		return fmt.Errorf("cannot start the stalled session again: %w", err)
	}
	last.restarts++
	last.since = now
	last.restarted = true
	return nil
}

// endProcesses ends what the stalled session left in the run base, such as a hung test; a detached tool stays.
func (w *StallWatch) endProcesses(ctx context.Context, run domain.Run, pids []int) {
	tools, err := w.d.Processes.Tools(ctx, run.WorktreeBase)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot find the tools of run %s", run.IssueKey)
	}
	left := slices.DeleteFunc(slices.Clone(pids), func(pid int) bool { return slices.Contains(tools, pid) })
	if err := w.d.Processes.Kill(left); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot end the processes of stalled run %s", run.IssueKey)
	}
}

// screenPrint is a print of the screen without its digits: clocks, counters and the status line change digits while
// nothing works, and a working session changes its words or its spinner.
func screenPrint(text string) [sha256.Size]byte {
	return sha256.Sum256([]byte(strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return -1
		}
		return r
	}, text)))
}

// newestTranscript is the newest change time of the Claude Code transcript of the agent session and of its
// subagents; zero when there is none.
func (w *StallWatch) newestTranscript(ctx context.Context, agentSession string) time.Time {
	var newest time.Time
	if w.d.ClaudeProjects == "" || agentSession == "" {
		return newest
	}
	for _, pattern := range []string{fmt.Sprintf("%s.jsonl", agentSession), filepath.Join(agentSession, "subagents", "*.jsonl")} {
		found, err := filepath.Glob(filepath.Join(w.d.ClaudeProjects, "*", pattern))
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot look for the transcripts of agent session %s", agentSession)
			continue
		}
		for _, path := range found {
			if info, err := os.Stat(path); err == nil && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
		}
	}
	return newest
}

// newestFile is the newest change time of a file or folder in the run base, without the heavy folders. A file that
// goes away while it is read is skipped.
func newestFile(base string) (time.Time, error) {
	var newest time.Time
	count := 0
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == base {
				return err
			}
			return nil
		}
		if d.IsDir() && path != base && slices.Contains(heavyFolders, d.Name()) {
			return filepath.SkipDir
		}
		count++
		if count > stallFileLimit {
			return filepath.SkipAll
		}
		if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest, err
}
