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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/transcript"
)

var heavyFolders = []string{".git", "node_modules", ".venv", "venv", "vendor", "target", "build", "dist", "__pycache__", ".gradle", ".cache", ".scratch", ".opencode", ".claude", ".agterm"}

const (
	stallFileLimit = 50000
	stallBusyQuiet = 30 * time.Minute
	stallFaultReminder = 30 * time.Minute
	stallReportLimit = 1 << 20
)

type IStallRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
}

type IStallSteps interface {
	Running() []domain.IssueKey
}

type IStallAsks interface {
	FindOpen(ctx context.Context, key domain.IssueKey) (domain.Ask, error)
}

type StallWatchData struct {
	Runs         IStallRuns
	Steps        IStallSteps
	Asks         IStallAsks
	Inbox        IRunLines
	Control      IControlRoom
	Progress     func(context.Context, string, string) (transcript.Progress, error)
	Waiting      func(domain.Run) (bool, error)
	Tick         time.Duration
	Quiet        time.Duration
	Recovery     time.Duration
	MaxNudges    int
	CheckTimeout time.Duration
	Now          func() time.Time
	Sleep        func(context.Context, time.Duration) error
}

type StallWatch struct {
	d    StallWatchData
	mu   sync.Mutex
	seen map[domain.IssueKey]*stallState
}

type stallState struct {
	files       [sha256.Size]byte
	reports     map[string][sha256.Size]byte
	activity    time.Time
	since       time.Time
	attempted   time.Time
	nudges      int
	escalatedAt time.Time
	initialized bool
	failedSince time.Time
	failedAt    time.Time
}

func NewStallWatch(d StallWatchData) *StallWatch {
	if d.Recovery <= 0 {
		d.Recovery = 5 * time.Minute
	}
	if d.MaxNudges <= 0 {
		d.MaxNudges = 2
	}
	if d.CheckTimeout <= 0 {
		d.CheckTimeout = 15 * time.Second
	}
	return &StallWatch{d: d, seen: map[domain.IssueKey]*stallState{}}
}

func (w *StallWatch) Run(ctx context.Context) error {
	for {
		if err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("stall watch failed")
		}
		if err := w.d.Sleep(ctx, w.d.Tick); err != nil {
			return fmt.Errorf("cannot wait for the next health check: %w", err)
		}
	}
}

func (w *StallWatch) Tick(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	listCtx, cancel := context.WithTimeout(ctx, w.d.CheckTimeout)
	runs, err := w.d.Runs.ListActive(listCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("cannot list the runs: %w", err)
	}
	running := w.d.Steps.Running()
	now := w.d.Now()
	watched := map[domain.IssueKey]bool{}
	summary := make([]string, len(runs))
	var checks sync.WaitGroup
	for n, run := range runs {
		if watched[run.IssueKey] {
			continue
		}
		watched[run.IssueKey] = true
		last := w.seen[run.IssueKey]
		if last == nil {
			last = &stallState{}
			w.seen[run.IssueKey] = last
		}
		checks.Add(1)
		go func() {
			defer checks.Done()
			checkCtx, stop := context.WithTimeout(ctx, w.d.CheckTimeout)
			defer stop()
			summary[n] = fmt.Sprintf("%s:checked", run.IssueKey)
			waits, err := w.waits(checkCtx, run, running)
			if err != nil {
				summary[n] = fmt.Sprintf("%s:failed", run.IssueKey)
				log.Warn().Ctx(checkCtx).Err(err).Msgf("cannot tell whether run %s waits", run.IssueKey)
				w.failed(ctx, run, last, now)
				return
			}
			if waits {
				summary[n] = fmt.Sprintf("%s:waiting", run.IssueKey)
				*last = stallState{}
				return
			}
			if err := w.look(checkCtx, run, last, now); err != nil {
				summary[n] = fmt.Sprintf("%s:failed", run.IssueKey)
				log.Warn().Ctx(checkCtx).Err(err).Msgf("cannot watch the progress of run %s", run.IssueKey)
				w.failed(ctx, run, last, now)
			} else {
				last.failedSince = time.Time{}
			}
		}()
	}
	checks.Wait()
	log.Info().Ctx(ctx).Msgf("run health scan: active=%d inspected=%d runs=%s", len(runs), len(watched), strings.Join(slices.DeleteFunc(summary, func(s string) bool { return s == "" }), ","))
	for key := range w.seen {
		if !watched[key] {
			delete(w.seen, key)
		}
	}
	return nil
}

func (w *StallWatch) failed(ctx context.Context, run domain.Run, last *stallState, now time.Time) {
	if last.failedSince.IsZero() {
		last.failedSince = now
	}
	if (!last.escalatedAt.IsZero() && now.Sub(last.escalatedAt) < max(stallFaultReminder, w.d.Recovery)) || now.Sub(last.failedSince) < w.d.Quiet || (!last.failedAt.IsZero() && now.Sub(last.failedAt) < w.d.Recovery) {
		return
	}
	last.failedAt = now
	ctx, cancel := context.WithTimeout(ctx, w.d.CheckTimeout)
	defer cancel()
	if err := w.d.Control.Send(ctx, run.Product, fmt.Sprintf("autopilot fault %s: periodic worker health checks keep failing or timing out. Inspect the native coordinator and worker activity; preserve busy agents, proofs, tests and valid waits.", run.IssueKey)); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot escalate failed health checks of run %s", run.IssueKey)
		return
	}
	last.escalatedAt = now
}

func (w *StallWatch) waits(ctx context.Context, run domain.Run, running []domain.IssueKey) (bool, error) {
	if run.SessionID == "" || run.WorktreeBase == "" || !run.EndedAt.IsZero() || slices.Contains(idlePhases, run.Phase) ||
		run.Pause != domain.PauseNone || slices.Contains(running, run.IssueKey) {
		return true, nil
	}
	_, err := w.d.Asks.FindOpen(ctx, run.IssueKey)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return false, fmt.Errorf("cannot find the open question of run %s: %w", run.IssueKey, err)
	}
	if w.d.Waiting != nil {
		return w.d.Waiting(run)
	}
	return false, nil
}

func (w *StallWatch) look(ctx context.Context, run domain.Run, last *stallState, now time.Time) error {
	files, reports, err := workFiles(ctx, run.WorktreeBase)
	if err != nil {
		return fmt.Errorf("cannot read the files of the run base: %w", err)
	}
	if last.reports == nil {
		last.reports = map[string][sha256.Size]byte{}
	}
	reportChanged := false
	for path, digest := range reports {
		if previous, ok := last.reports[path]; !ok || digest != previous {
			reportChanged = true
			last.reports[path] = digest
		}
	}
	var progress transcript.Progress
	if w.d.Progress != nil {
		progress, err = w.d.Progress(ctx, run.WorktreeBase, run.AgentSession)
		if err != nil && last.initialized && files == last.files && !reportChanged {
			return fmt.Errorf("cannot read worker activity of run %s: %w", run.IssueKey, err)
		}
		if err != nil && last.initialized {
			log.Warn().Ctx(ctx).Err(err).Msgf("run %s changed work files or completed reports but its native activity could not be read", run.IssueKey)
		}
	}
	if !last.initialized {
		last.files = files
		last.activity = progress.At
		last.since = now
		last.initialized = true
		if err != nil {
			return fmt.Errorf("cannot read initial worker activity: %w", err)
		}
		return nil
	}
	if files != last.files || reportChanged || progress.At.After(last.activity) {
		if last.nudges > 0 {
			log.Info().Ctx(ctx).Msgf("run %s recovered: meaningful work advanced after its health nudge", run.IssueKey)
		}
		*last = stallState{files: files, reports: last.reports, activity: progress.At, since: now, initialized: true}
		return nil
	}
	if !last.escalatedAt.IsZero() && now.Sub(last.escalatedAt) < max(stallFaultReminder, w.d.Recovery) {
		return nil
	}
	// a native running record can outlive its process, so unchanged records get a read-only audit, never a kill.
	if progress.Busy {
		if now.Sub(last.since) < stallBusyQuiet || (!last.attempted.IsZero() && now.Sub(last.attempted) < w.d.Recovery) {
			return nil
		}
		last.attempted = now
		line := fmt.Sprintf("autopilot fault %s: native shell records stayed unchanged for %s; process liveness is unverified. Perform a read-only liveness audit of the coordinator and existing worker IDs. Preserve genuinely running tests, proofs, busy agents and valid waits. Do not interrupt or restart them; recover a dead worker only after checking its real process.", run.IssueKey, now.Sub(last.since).Round(time.Minute))
		if err := w.d.Control.Send(ctx, run.Product, line); err != nil {
			return fmt.Errorf("cannot request a shell liveness audit for run %s: %w", run.IssueKey, err)
		}
		last.escalatedAt = now
		log.Warn().Ctx(ctx).Msgf("run %s has unchanged native shell records: queued a read-only liveness audit", run.IssueKey)
		return nil
	}
	if now.Sub(last.since) < w.d.Quiet {
		return nil
	}
	if !last.attempted.IsZero() && now.Sub(last.attempted) < w.d.Recovery {
		return nil
	}
	last.attempted = now
	if !last.escalatedAt.IsZero() || last.nudges >= w.d.MaxNudges {
		line := fmt.Sprintf("autopilot fault %s: no meaningful work after %d health nudges. Check the coordinator inbox and existing worker IDs; recover the same workers and confirm real progress. Preserve running proofs, tests and valid waits; do not blindly restart.", run.IssueKey, last.nudges)
		if err := w.d.Control.Send(ctx, run.Product, line); err != nil {
			return fmt.Errorf("cannot escalate stalled run %s: %w", run.IssueKey, err)
		}
		last.escalatedAt = now
		log.Warn().Ctx(ctx).Msgf("run %s failed health recovery after %d nudges: queued a control-room fault", run.IssueKey, last.nudges)
		return nil
	}
	last.nudges++
	line := fmt.Sprintf("control room: health check %d: no meaningful work for %s. Check your current workers by their existing IDs. Resume a stale worker or handle its missing completion notification; confirm recovery with product work or a completed report. Keep the same worker IDs. Preserve busy agents, proofs, tests and valid owner, QA, resource or dependency waits; continue the run", last.nudges, now.Sub(last.since).Round(time.Minute))
	if err := w.d.Inbox.Put(run, line); err != nil {
		return fmt.Errorf("cannot nudge stalled run %s: %w", run.IssueKey, err)
	}
	log.Warn().Ctx(ctx).Msgf("run %s stalled: queued health nudge %d, awaiting meaningful work", run.IssueKey, last.nudges)
	return nil
}

func workFiles(ctx context.Context, base string) ([sha256.Size]byte, map[string][sha256.Size]byte, error) {
	hash := sha256.New()
	reports := map[string][sha256.Size]byte{}
	count := 0
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if path == base {
				return err
			}
			return nil
		}
		if d.IsDir() {
			if path != base && slices.Contains(heavyFolders, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		count++
		if count > stallFileLimit {
			return errors.New("run file scan exceeded its limit")
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		if filepath.Ext(d.Name()) == ".log" || slices.Contains([]string{"run-log.md", "inbox.md", "status.json", "health.json"}, d.Name()) {
			return nil
		}
		if filepath.Dir(rel) == "." && d.Name() != "PLAN.md" {
			return nil
		}
		if strings.HasPrefix(rel, fmt.Sprintf("run%c", filepath.Separator)) {
			name := d.Name()
			if filepath.Dir(rel) != runFolder {
				return nil
			}
			if !slices.Contains([]string{"plan.json", "criteria.json", "qa-tests.json", "review-findings.json"}, name) {
				role, number, ok := strings.Cut(strings.TrimSuffix(name, ".md"), "-")
				if !ok || filepath.Ext(name) != ".md" || !slices.Contains([]string{"builder", "qa", "reviewer"}, role) {
					return nil
				}
				if n, err := strconv.Atoi(number); err != nil || n <= 0 {
					return nil
				}
				info, err := d.Info()
				if err != nil || !info.Mode().IsRegular() || info.Size() > stallReportLimit {
					return nil
				}
				body, err := os.ReadFile(path)
				if err != nil {
					return fmt.Errorf("cannot read the worker report: %w", err)
				}
				sections := map[string]string{}
				var section string
				for _, line := range strings.Split(string(body), "\n") {
					if heading, ok := strings.CutPrefix(strings.TrimSpace(line), "### "); ok {
						section = heading
						continue
					}
					sections[section] = fmt.Sprintf("%s\n%s", sections[section], line)
				}
				status := strings.TrimSpace(sections["Status"])
				if status != "done" && !strings.HasPrefix(status, "blocked: ") {
					return nil
				}
				required := []string{"Summary", "Files Modified", "Tests", "Risks"}
				if role == "reviewer" {
					required = []string{"Summary", "Verdict", "Completion", "Blocking"}
				}
				for _, heading := range required {
					if strings.TrimSpace(sections[heading]) == "" {
						return nil
					}
				}
				reports[rel] = sha256.Sum256(body)
				return nil
			}
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			fmt.Fprintf(hash, "%s\x00%d\x00%d\n", rel, info.Size(), info.ModTime().UnixNano())
		}
		return nil
	})
	var digest [sha256.Size]byte
	copy(digest[:], hash.Sum(nil))
	return digest, reports, err
}
