package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/domain"
)

// IRunInboxRuns finds the runs whose inbox the service keeps.
type IRunInboxRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	ListActive(ctx context.Context) ([]domain.Run, error)
}

// IRunInboxSessions checks a run session and types its wake line.
type IRunInboxSessions interface {
	IWakeSessions
	Realized(ctx context.Context, sessionID string) (bool, error)
	Harness(ctx context.Context, sessionID string) (string, error)
}

type RunInboxData struct {
	Projects   IControlProjects
	Runs       IRunInboxRuns
	Sessions   IRunInboxSessions
	QuotaReady QuotaReady
	// Tick is the pause between two looks for lines that wait with no waiter.
	Tick time.Duration
	Now  func() time.Time
}

// RunInbox keeps the lines for a run session in `run/inbox.md` of its run base until the session's waiter
// (`autopilot inbox wait --run <KEY>`) takes them. The file outlives a restart of the service and of the session.
type RunInbox struct {
	d      RunInboxData
	mu     sync.Mutex
	room   *waitRoom
	wokeAt map[domain.IssueKey]time.Time
}

func NewRunInbox(d RunInboxData) *RunInbox {
	return &RunInbox{d: d, room: newWaitRoom(), wokeAt: map[domain.IssueKey]time.Time{}}
}

func inboxPath(run domain.Run) string {
	return filepath.Join(run.WorktreeBase, runFolder, inboxFile)
}

// Put adds a line to the inbox of the run and wakes its waiter.
func (b *RunInbox) Put(run domain.Run, line string) error {
	b.mu.Lock()
	err := appendLine(inboxPath(run), line)
	b.mu.Unlock()
	if err != nil {
		return fmt.Errorf("cannot write the inbox of run %s: %w", run.IssueKey, err)
	}
	b.room.notify()
	return nil
}

// Take waits for the lines of the run's inbox and empties it, until the context ends. It returns every waiting line.
func (b *RunInbox) Take(ctx context.Context, key domain.IssueKey) (string, error) {
	run, err := b.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return "", fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if run.WorktreeBase == "" {
		return "", fmt.Errorf("run %s has no run base yet", key)
	}
	path := inboxPath(run)
	return take(ctx, b.room, string(key), func() (string, bool, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		body, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("cannot read the inbox of run %s: %w", key, err)
		}
		lines := strings.TrimSpace(string(body))
		if err := os.Remove(path); err != nil {
			return "", false, fmt.Errorf("cannot empty the inbox of run %s: %w", key, err)
		}
		return lines, lines != "", nil
	})
}

// Run looks each tick for run inboxes whose lines wait with no waiter, until the context ends.
func (b *RunInbox) Run(ctx context.Context) {
	ticker := time.NewTicker(b.d.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.Pump(ctx)
		}
	}
}

// Pump types the wake line into a living run session whose inbox waited inboxWakeAfter with no waiter: a session that
// started before the inbox, or that forgot to start its waiter again. It waits for the prompt, and for an empty input.
func (b *RunInbox) Pump(ctx context.Context) {
	runs, err := b.d.Runs.ListActive(ctx)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot list the runs for their inboxes")
		return
	}
	now := b.d.Now()
	for _, run := range runs {
		if b.d.Projects != nil && run.Phase != "planning" && run.Phase != "todo" && projectBarrier(runs, b.d.Projects, run) != "" { continue }
		if run.SessionID == "" || run.WorktreeBase == "" || (run.Pause != domain.PauseNone && run.Pause != domain.PauseStep) || b.room.attached(string(run.IssueKey)) {
			continue
		}
		info, err := os.Stat(inboxPath(run))
		if err != nil || now.Sub(info.ModTime()) < inboxWakeAfter {
			continue
		}
		if woke, ok := b.wokeAt[run.IssueKey]; ok && now.Sub(woke) < inboxWakeAgain {
			continue
		}
		if err := b.wake(ctx, run); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot wake the inbox waiter of run %s", run.IssueKey)
		}
	}
}

func (b *RunInbox) wake(ctx context.Context, run domain.Run) error {
	live, err := b.d.Sessions.Realized(ctx, run.SessionID)
	if errors.Is(err, agterm.ErrNoSession) || (err == nil && !live) {
		return nil
	}
	if err != nil {
		return err
	}
	harness, err := b.d.Sessions.Harness(ctx, run.SessionID)
	if err != nil {
		return err
	}
	screen, err := b.d.Sessions.Text(ctx, run.SessionID)
	if err != nil {
		return err
	}
	if (harness == harnessClaude && !agterm.Ready(screen)) || (harness == harnessOpenCode && !agterm.Idle(screen)) ||
		(harness == harnessAntigravity && !agterm.AntigravityReady(screen)) {
		return nil
	}
	woke, err := typeLine(ctx, typeLineData{
		sessions:   b.d.Sessions,
		sessionID:  run.SessionID,
		line:       fmt.Sprintf(runWakeLine, run.IssueKey),
		model:      run.Model,
		quotaReady: b.d.QuotaReady,
	})
	if err != nil {
		return err
	}
	if woke {
		log.Warn().Ctx(ctx).Msgf("run %s has no inbox waiter: typed the wake line", run.IssueKey)
		b.wokeAt[run.IssueKey] = b.d.Now()
	}
	return nil
}
