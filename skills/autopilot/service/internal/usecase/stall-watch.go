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
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/transcript"
)

var heavyFolders = []string{".git", "node_modules", ".venv", "venv", "vendor", "target", "build", "dist", "__pycache__", ".gradle", ".cache", ".scratch", ".opencode", ".claude", ".agterm"}

const (
	stallFileLimit     = 50000
	stallBusyQuiet     = 30 * time.Minute
	stallFaultReminder = 30 * time.Minute
	stallReportLimit   = 1 << 20
	stallBlockerTTL    = 5 * time.Minute
	hostWaitEscalate   = time.Hour
	hostWaitLimit      = 24 * time.Hour
	// stallResumeTimeout bounds one resume line: it can start a gone session again, which takes longer than a check.
	stallResumeTimeout = 2 * time.Minute
)

type IStallRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
	Loops(ctx context.Context, key domain.IssueKey) (map[domain.Loop]int, error)
}

type IStallSteps interface {
	Running() []domain.IssueKey
}

type IStallRefusals interface {
	PausedAnswers() map[domain.IssueKey]time.Time
	ForgetPausedAnswer(key domain.IssueKey, at time.Time)
}

type IStallAsks interface {
	FindOpen(ctx context.Context, key domain.IssueKey) (domain.Ask, error)
}

// IStallHostWaits reads and ends the host waits of the runs, and marks their one escalation.
type IStallHostWaits interface {
	FindOpen(ctx context.Context, key domain.IssueKey) (domain.HostWait, error)
	Escalate(ctx context.Context, wait domain.HostWait, now time.Time) error
	End(ctx context.Context, key domain.IssueKey) error
}

type IStallProcesses interface {
	Execution(ctx context.Context, dir string) ([]int, error)
	CPUTimes(ctx context.Context, pids []int) (map[int]time.Duration, error)
}

type StallWatchData struct {
	Runs         IStallRuns
	Steps        IStallSteps
	Asks         IStallAsks
	Inbox        IRunLines
	Control      IControlRoom
	Processes    IStallProcesses
	RepairStopped func(context.Context, domain.IssueKey) (bool, error)
	Progress     func(context.Context, domain.Run) (transcript.Progress, error)
	Waiting      func(domain.Run) (bool, error)
	Blockers     func(context.Context, []string) (map[string][]linear.IssueRef, error)
	HostWaits    IStallHostWaits
	// Refusals and Waker resume a run stranded by exit 76 with no pause; either nil turns that check off.
	Refusals IStallRefusals
	Waker    IRunWaker
	// HostWaitEscalate is the age of a host wait that sends its one control-room line; HostWaitLimit ends it.
	HostWaitEscalate time.Duration
	HostWaitLimit    time.Duration
	BlockerTTL   time.Duration
	Tick         time.Duration
	Quiet        time.Duration
	Recovery     time.Duration
	MaxNudges    int
	CheckTimeout time.Duration
	Now          func() time.Time
	Sleep        func(context.Context, time.Duration) error
}

type StallWatch struct {
	d           StallWatchData
	mu          sync.Mutex
	seen        map[domain.IssueKey]*stallState
	blockersMu  sync.Mutex
	blockers    map[domain.IssueKey]blockerState
	blockersGen uint64
}

type blockerState struct {
	blocked   bool
	checkedAt time.Time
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
	cpu         map[int]time.Duration
	sampled     time.Time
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
	if d.BlockerTTL <= 0 {
		d.BlockerTTL = stallBlockerTTL
	}
	if d.HostWaitEscalate <= 0 {
		d.HostWaitEscalate = hostWaitEscalate
	}
	if d.HostWaitLimit <= 0 {
		d.HostWaitLimit = hostWaitLimit
	}
	return &StallWatch{
		d:        d,
		seen:     map[domain.IssueKey]*stallState{},
		blockers: map[domain.IssueKey]blockerState{},
	}
}

func (w *StallWatch) InvalidateBlockers(keys ...domain.IssueKey) {
	w.blockersMu.Lock()
	defer w.blockersMu.Unlock()
	w.blockersGen++
	if len(keys) == 0 {
		clear(w.blockers)
		return
	}
	for _, key := range keys {
		delete(w.blockers, domain.IssueKey(strings.ToUpper(string(key))))
	}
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
	watchedUpper := map[domain.IssueKey]bool{}
	summary := make([]string, len(runs))
	type watchItem struct {
		index int
		run   domain.Run
		last  *stallState
	}
	items := make([]watchItem, 0, len(runs))
	for n, run := range runs {
		if watched[run.IssueKey] {
			continue
		}
		watched[run.IssueKey] = true
		watchedUpper[domain.IssueKey(strings.ToUpper(string(run.IssueKey)))] = true
		last := w.seen[run.IssueKey]
		if last == nil {
			last = &stallState{}
			w.seen[run.IssueKey] = last
		}
		items = append(items, watchItem{index: n, run: run, last: last})
	}
	active := make([]bool, len(items))
	var waitChecks sync.WaitGroup
	for i, item := range items {
		waitChecks.Add(1)
		go func() {
			defer waitChecks.Done()
			checkCtx, stop := context.WithTimeout(ctx, w.d.CheckTimeout)
			defer stop()
			if w.d.RepairStopped != nil {
				repaired, err := w.d.RepairStopped(checkCtx, item.run.IssueKey)
				if err != nil {
					summary[item.index] = fmt.Sprintf("%s:failed", item.run.IssueKey)
					log.Warn().Ctx(checkCtx).Err(err).Msgf("cannot repair unexpected stops of run %s", item.run.IssueKey)
					w.failed(ctx, item.run, item.last, now)
					return
				}
				if repaired {
					summary[item.index] = fmt.Sprintf("%s:repaired-stop", item.run.IssueKey)
					item.last.failedSince = time.Time{}
					return
				}
			}
			waits, err := w.waits(checkCtx, item.run, running)
			if err != nil {
				summary[item.index] = fmt.Sprintf("%s:failed", item.run.IssueKey)
				log.Warn().Ctx(checkCtx).Err(err).Msgf("cannot tell whether run %s waits", item.run.IssueKey)
				w.failed(ctx, item.run, item.last, now)
				return
			}
			if waits {
				summary[item.index] = fmt.Sprintf("%s:waiting", item.run.IssueKey)
				*item.last = stallState{}
				return
			}
			active[i] = true
		}()
	}
	waitChecks.Wait()
	candidates := make([]watchItem, 0, len(items))
	candidateKeys := make([]domain.IssueKey, 0, len(items))
	for i, item := range items {
		if active[i] {
			candidates = append(candidates, item)
			candidateKeys = append(candidateKeys, item.run.IssueKey)
		}
	}
	blocked := w.checkBlockers(ctx, candidateKeys, now)
	var lookChecks sync.WaitGroup
	for _, item := range candidates {
		if blocked[item.run.IssueKey] {
			summary[item.index] = fmt.Sprintf("%s:waiting", item.run.IssueKey)
			*item.last = stallState{}
			continue
		}
		lookChecks.Add(1)
		go func() {
			defer lookChecks.Done()
			if item.run.Phase == blockedPhase {
				checkCtx, stop := context.WithTimeout(ctx, w.d.CheckTimeout)
				defer stop()
				waiting, err := w.lookBlocked(checkCtx, item.run, item.last, now)
				if err != nil {
					summary[item.index] = fmt.Sprintf("%s:failed", item.run.IssueKey)
					log.Warn().Ctx(checkCtx).Err(err).Msgf("cannot check blocked run %s", item.run.IssueKey)
					w.failed(ctx, item.run, item.last, now)
				} else if waiting {
					summary[item.index] = fmt.Sprintf("%s:waiting", item.run.IssueKey)
					*item.last = stallState{}
				} else {
					summary[item.index] = fmt.Sprintf("%s:checked", item.run.IssueKey)
					item.last.failedSince = time.Time{}
				}
				return
			}
			summary[item.index] = fmt.Sprintf("%s:checked", item.run.IssueKey)
			if err := w.look(ctx, item.run, item.last, now); err != nil {
				summary[item.index] = fmt.Sprintf("%s:failed", item.run.IssueKey)
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot watch the progress of run %s", item.run.IssueKey)
				w.failed(ctx, item.run, item.last, now)
			} else {
				item.last.failedSince = time.Time{}
			}
		}()
	}
	lookChecks.Wait()
	log.Info().Ctx(ctx).Msgf("run health scan: active=%d inspected=%d runs=%s", len(runs), len(watched), strings.Join(slices.DeleteFunc(summary, func(s string) bool { return s == "" }), ","))
	for key := range w.seen {
		if !watched[key] {
			delete(w.seen, key)
		}
	}
	w.blockersMu.Lock()
	for key := range w.blockers {
		if !watchedUpper[key] {
			delete(w.blockers, key)
		}
	}
	w.blockersMu.Unlock()
	return nil
}

func (w *StallWatch) checkBlockers(ctx context.Context, keys []domain.IssueKey, now time.Time) map[domain.IssueKey]bool {
	blocked := map[domain.IssueKey]bool{}
	if w.d.Blockers == nil || len(keys) == 0 {
		return blocked
	}
	w.blockersMu.Lock()
	startGen := w.blockersGen
	var stale []domain.IssueKey
	var staleStrings []string
	for _, key := range keys {
		norm := domain.IssueKey(strings.ToUpper(string(key)))
		if entry, ok := w.blockers[norm]; ok && now.Sub(entry.checkedAt) < w.d.BlockerTTL {
			blocked[key] = entry.blocked
			continue
		}
		stale = append(stale, key)
		staleStrings = append(staleStrings, string(key))
	}
	w.blockersMu.Unlock()
	if len(stale) == 0 {
		return blocked
	}
	blockCtx, stop := context.WithTimeout(ctx, w.d.CheckTimeout)
	refsByKey, err := w.d.Blockers(blockCtx, staleStrings)
	stop()
	if err != nil {
		log.Warn().Ctx(blockCtx).Err(err).Msgf("cannot read Linear blockers for %d active run(s)", len(stale))
		w.blockersMu.Lock()
		for _, key := range stale {
			norm := domain.IssueKey(strings.ToUpper(string(key)))
			if entry, ok := w.blockers[norm]; ok && now.Sub(entry.checkedAt) < 2*w.d.BlockerTTL {
				blocked[key] = entry.blocked
			}
		}
		w.blockersMu.Unlock()
		return blocked
	}
	w.blockersMu.Lock()
	for _, key := range stale {
		norm := domain.IssueKey(strings.ToUpper(string(key)))
		refs := refsByKey[string(key)]
		if refs == nil {
			refs = refsByKey[string(norm)]
		}
		isBlocked := slices.ContainsFunc(refs, linear.IssueRef.Open)
		blocked[key] = isBlocked
		if w.blockersGen == startGen {
			w.blockers[norm] = blockerState{blocked: isBlocked, checkedAt: now}
		}
	}
	w.blockersMu.Unlock()
	return blocked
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
	if !run.EndedAt.IsZero() {
		return true, nil
	}
	onHost, err := w.hostWaits(ctx, run)
	if err != nil {
		return false, err
	}
	if onHost || run.Pause != domain.PauseNone || slices.Contains(running, run.IssueKey) {
		return true, nil
	}
	if run.Phase != blockedPhase && (run.SessionID == "" || run.WorktreeBase == "" || slices.Contains(idlePhases, run.Phase)) {
		return true, nil
	}
	_, err = w.d.Asks.FindOpen(ctx, run.IssueKey)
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

// hostWaits reports whether the run waits for a host request the control room sent for it. It ends a wait at its
// limit, and tells the control room once when the wait is open too long.
func (w *StallWatch) hostWaits(ctx context.Context, run domain.Run) (bool, error) {
	if w.d.HostWaits == nil {
		return false, nil
	}
	wait, err := w.d.HostWaits.FindOpen(ctx, run.IssueKey)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot find the host wait of run %s: %w", run.IssueKey, err)
	}
	age := w.d.Now().Sub(wait.CreatedAt)
	if age >= w.d.HostWaitLimit {
		if err := w.d.HostWaits.End(ctx, run.IssueKey); err != nil {
			return false, fmt.Errorf("cannot end the host wait of run %s: %w", run.IssueKey, err)
		}
		log.Info().Ctx(ctx).Msgf("run %s: its host request stayed open for %s, so it is no longer a valid wait", run.IssueKey, age.Round(time.Minute))
		return false, nil
	}
	if age < w.d.HostWaitEscalate || !wait.EscalatedAt.IsZero() {
		return true, nil
	}
	line := fmt.Sprintf(
		"autopilot fault %s: the host request of this run has been open for %s (since %s): %s. Check that the owner delivered it on the Mac and the host session works on it, or send it again; tell the run with autopilot tell %s when it is done. The stall watch counts it as a wait for %s at most.",
		run.IssueKey, age.Round(time.Minute), wait.CreatedAt.UTC().Format(time.RFC3339), wait.Request, run.IssueKey, w.d.HostWaitLimit,
	)
	if err := w.d.Control.Send(ctx, run.Product, line); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot escalate the open host request of run %s", run.IssueKey)
		return true, nil
	}
	if err := w.d.HostWaits.Escalate(ctx, wait, w.d.Now()); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("run %s: the host request escalation went out, but it was not marked", run.IssueKey)
		return true, nil
	}
	log.Warn().Ctx(ctx).Msgf("run %s: its host request stayed open for %s: queued a control-room fault", run.IssueKey, age.Round(time.Minute))
	return true, nil
}

func (w *StallWatch) lookBlocked(ctx context.Context, run domain.Run, last *stallState, now time.Time) (bool, error) {
	loops, err := w.d.Runs.Loops(ctx, run.IssueKey)
	if err != nil {
		return false, fmt.Errorf("cannot read the loops of blocked run %s: %w", run.IssueKey, err)
	}
	resumes := loops[domain.LoopResume]
	if resumes >= maxResumes {
		return true, nil
	}
	since := run.UpdatedAt
	if since.IsZero() {
		if last.since.IsZero() {
			last.since = now
			return false, nil
		}
		since = last.since
	}
	reminder := max(stallFaultReminder, w.d.Recovery)
	if now.Sub(since) < reminder {
		return false, nil
	}
	if !last.escalatedAt.IsZero() && now.Sub(last.escalatedAt) < reminder {
		return false, nil
	}
	runDir := engine.RunFolder(run.WorktreeBase)
	line := fmt.Sprintf(
		"autopilot fault %s: run has been blocked for %s (previous phase %s, resumes %d/%d) with no open ask or blocker; proof: %s; fix: inspect the run log and reports under %s, fix any root cause, and run autopilot resume %s (or cancel if unrecoverable)",
		run.IssueKey, now.Sub(since).Round(time.Minute), run.PreviousPhase, resumes, maxResumes, runDir, runDir, run.IssueKey,
	)
	if err := w.d.Control.Send(ctx, run.Product, line); err != nil {
		return false, fmt.Errorf("cannot escalate blocked run %s: %w", run.IssueKey, err)
	}
	last.escalatedAt = now
	log.Warn().Ctx(ctx).Msgf("run %s stayed blocked for %s with no ask or blocker: queued a control-room fault", run.IssueKey, now.Sub(since).Round(time.Minute))
	return false, nil
}

func (w *StallWatch) look(tickCtx context.Context, run domain.Run, last *stallState, now time.Time) error {
	ctx, stop := context.WithTimeout(tickCtx, w.d.CheckTimeout)
	defer stop()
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
	grew := w.cpuGrew(ctx, run, last, now)
	var progress transcript.Progress
	if w.d.Progress != nil {
		progress, err = w.d.Progress(ctx, run)
		if err != nil && last.initialized && files == last.files && !reportChanged && !grew {
			return fmt.Errorf("cannot read worker activity of run %s: %w", run.IssueKey, err)
		}
		if err != nil && last.initialized {
			log.Warn().Ctx(ctx).Err(err).Msgf("run %s changed work files, completed reports or used cpu but its native activity could not be read", run.IssueKey)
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
	if files != last.files || reportChanged || progress.At.After(last.activity) || grew {
		if last.nudges > 0 {
			log.Info().Ctx(ctx).Msgf("run %s recovered: meaningful work advanced after its health nudge", run.IssueKey)
		}
		*last = stallState{files: files, reports: last.reports, activity: progress.At, since: now, initialized: true, cpu: last.cpu, sampled: last.sampled}
		return nil
	}
	if resumed, err := w.resumeRefused(tickCtx, run, last, now); resumed || err != nil {
		return err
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

// resumeRefused sends the resume line to a quiet run whose last gate or red answer was exit 76: the waits check
// already found no pause on its row, so no other resume line would come. A failed line waits for the recovery
// cooldown, because each one can start the session again and ask the owner for help.
func (w *StallWatch) resumeRefused(ctx context.Context, run domain.Run, last *stallState, now time.Time) (bool, error) {
	if w.d.Refusals == nil || w.d.Waker == nil || now.Sub(last.since) < w.d.Quiet {
		return false, nil
	}
	at, ok := w.d.Refusals.PausedAnswers()[run.IssueKey]
	if !ok {
		return false, nil
	}
	if !last.attempted.IsZero() && now.Sub(last.attempted) < w.d.Recovery {
		return true, nil
	}
	last.attempted = now
	ctx, cancel := context.WithTimeout(ctx, stallResumeTimeout)
	defer cancel()
	if err := w.d.Waker.Deliver(ctx, run.IssueKey, fmt.Sprintf(resumedLine, run.IssueKey)); err != nil {
		return false, fmt.Errorf("cannot resume run %s after its exit 76: %w", run.IssueKey, err)
	}
	w.d.Refusals.ForgetPausedAnswer(run.IssueKey, at)
	*last = stallState{files: last.files, reports: last.reports, activity: last.activity, since: now, initialized: true, cpu: last.cpu, sampled: last.sampled}
	log.Warn().Ctx(ctx).Msgf("run %s got exit 76 at %s but has no pause: sent the resume line", run.IssueKey, at.Format(time.RFC3339))
	return true, nil
}

func (w *StallWatch) cpuGrew(ctx context.Context, run domain.Run, last *stallState, now time.Time) bool {
	if w.d.Processes == nil {
		return false
	}
	previous, elapsed := last.cpu, now.Sub(last.sampled)
	last.cpu, last.sampled = nil, now
	pids, err := w.d.Processes.Execution(ctx, run.WorktreeBase)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot list the commands of run %s: its cpu time is not counted", run.IssueKey)
		return false
	}
	times, err := w.d.Processes.CPUTimes(ctx, pids)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the cpu time of run %s: it is not counted", run.IssueKey)
		return false
	}
	last.cpu = times
	for pid, used := range times {
		before, ok := previous[pid]
		if growth := used - before; ok && growth > 0 && growth*60 >= elapsed {
			log.Debug().Ctx(ctx).Msgf("run %s: process %d used %s of cpu in %s: counted as progress", run.IssueKey, pid, growth, elapsed.Round(time.Second))
			return true
		}
	}
	return false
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
		if strings.HasPrefix(rel, fmt.Sprintf("run%c", filepath.Separator)) && filepath.Dir(rel) != filepath.Join(runFolder, checkpointFolder) {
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
