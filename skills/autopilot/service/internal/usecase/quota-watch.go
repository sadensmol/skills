package usecase

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/antigravity"
	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	quotaDefaultTick     = 30 * time.Second
	quotaResetGrace      = 10 * time.Second
	quotaFallbackRecheck = time.Minute
	quotaWakeCooldown    = 5 * time.Minute
	quotaControlWakeLine = "autopilot quota reset: resume interrupted work, continue any interrupted subagents by their existing IDs, and audit all active runs"
	quotaRunWakeLine     = "autopilot quota reset %s: continue the run; continue any interrupted subagent by its existing ID and check pending work"
)

type IQuotaRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
}

type IQuotaSessions interface {
	SessionByName(ctx context.Context, workspace, name string) (string, error)
	Realized(ctx context.Context, sessionID string) (bool, error)
	Harness(ctx context.Context, sessionID string) (string, error)
	Text(ctx context.Context, sessionID string) (string, error)
}

type QuotaWatchData struct {
	AgtermWorkspace string
	Runs            IQuotaRuns
	Steps           IStallSteps
	Sessions        IQuotaSessions
	Control         IControlRoom
	Waker           IRunWaker
	Usage           func(ctx context.Context) (antigravity.Quota, error)
	Tick            time.Duration
	Now             func() time.Time
	Sleep           func(context.Context, time.Duration) error
}

type quotaEntry struct {
	fingerprint [sha256.Size]byte
	wokeAt      time.Time
}

type quotaTarget struct {
	sessionID string
	control   bool
	run       domain.Run
	family    string
}

// QuotaWatch detects Antigravity sessions stopped on 429 quota exhaustion and wakes them once `agy usage --json`
// reports remaining quota again.
type QuotaWatch struct {
	d         QuotaWatchData
	mu        sync.Mutex
	seen      map[string]quotaEntry
	nextCheck map[string]time.Time
}

func NewQuotaWatch(d QuotaWatchData) *QuotaWatch {
	if d.Tick <= 0 {
		d.Tick = quotaDefaultTick
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &QuotaWatch{
		d:         d,
		seen:      map[string]quotaEntry{},
		nextCheck: map[string]time.Time{},
	}
}

func (w *QuotaWatch) Run(ctx context.Context) error {
	for {
		if err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("quota watch failed")
		}
		if err := w.d.Sleep(ctx, w.d.Tick); err != nil {
			return fmt.Errorf("cannot wait for the next quota check: %w", err)
		}
	}
}

// Ready reports whether quota for model's family is currently available, honoring the ResetAt+10s exhaustion cache.
func (w *QuotaWatch) Ready(ctx context.Context, model string) (bool, error) {
	if w.d.Usage == nil {
		return true, nil
	}
	var fetched *antigravity.Quota
	return w.available(ctx, antigravity.QuotaFamily(model), w.d.Now(), &fetched)
}

func (w *QuotaWatch) Tick(ctx context.Context) error {
	if w.d.Usage == nil {
		return nil
	}
	candidates, err := w.candidates(ctx)
	if err != nil {
		return err
	}
	activeIDs := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		activeIDs[c.sessionID] = true
	}
	w.pruneSeen(activeIDs)
	if len(candidates) == 0 {
		return nil
	}
	now := w.d.Now()
	var exhausted []quotaTarget
	for _, c := range candidates {
		screen, err := w.d.Sessions.Text(ctx, c.sessionID)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot read screen of session %s for quota check", c.sessionID)
			continue
		}
		if !agterm.AntigravityQuotaExhausted(screen) {
			w.clearSeen(c.sessionID)
			continue
		}
		fp := sha256.Sum256([]byte(agterm.AntigravityLastTurn(screen)))
		if !w.trackAndAllow(c.sessionID, fp, now) {
			continue
		}
		model := c.run.Model
		if model == "" {
			lines := strings.Split(strings.TrimRight(screen, " \n"), "\n")
			model = strings.TrimSpace(lines[len(lines)-1])
		}
		c.family = antigravity.QuotaFamily(model)
		exhausted = append(exhausted, c)
	}
	if len(exhausted) == 0 {
		return nil
	}
	var fetched *antigravity.Quota
	for _, target := range exhausted {
		ok, err := w.available(ctx, target.family, now, &fetched)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot probe antigravity quota for %s", target.family)
			continue
		}
		if !ok {
			continue
		}
		fresh, err := w.d.Sessions.Text(ctx, target.sessionID)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot re-read screen of session %s before quota wake", target.sessionID)
			continue
		}
		if !agterm.AntigravityQuotaExhausted(fresh) {
			w.clearSeen(target.sessionID)
			continue
		}
		freshFP := sha256.Sum256([]byte(agterm.AntigravityLastTurn(fresh)))
		if !w.trackAndAllow(target.sessionID, freshFP, now) {
			continue
		}
		if target.control {
			if w.d.Control == nil {
				continue
			}
			if err := w.d.Control.Send(ctx, "", quotaControlWakeLine); err != nil {
				log.Warn().Ctx(ctx).Err(err).Msg("cannot wake control room after quota reset")
				continue
			}
			w.markWoken(target.sessionID, freshFP, now)
			log.Info().Ctx(ctx).Msg("antigravity quota reset: queued recovery line for control room")
			continue
		}
		if w.d.Waker == nil {
			continue
		}
		if err := w.d.Waker.Deliver(ctx, target.run.IssueKey, fmt.Sprintf(quotaRunWakeLine, target.run.IssueKey)); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot wake run %s after quota reset", target.run.IssueKey)
			continue
		}
		w.markWoken(target.sessionID, freshFP, now)
		log.Info().Ctx(ctx).Msgf("antigravity quota reset: delivered recovery line for run %s", target.run.IssueKey)
	}
	return nil
}

func (w *QuotaWatch) candidates(ctx context.Context) ([]quotaTarget, error) {
	var out []quotaTarget
	if w.d.Control != nil {
		if controlID, err := w.d.Sessions.SessionByName(ctx, w.d.AgtermWorkspace, controlSession); err == nil {
			if harness, err := w.d.Sessions.Harness(ctx, controlID); err == nil && harness == harnessAntigravity {
				out = append(out, quotaTarget{sessionID: controlID, control: true})
			}
		}
	}
	if w.d.Runs == nil {
		return out, nil
	}
	runs, err := w.d.Runs.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot list active runs for quota watch: %w", err)
	}
	var running []domain.IssueKey
	if w.d.Steps != nil {
		running = w.d.Steps.Running()
	}
	for _, run := range runs {
		if run.SessionID == "" || !run.EndedAt.IsZero() || run.Pause != domain.PauseNone ||
			slices.Contains(idlePhases, run.Phase) || run.Phase == donePhase || run.Phase == canceledPhase ||
			slices.Contains(running, run.IssueKey) {
			continue
		}
		if run.Harness != "" && run.Harness != harnessAntigravity {
			continue
		}
		live, err := w.d.Sessions.Realized(ctx, run.SessionID)
		if errors.Is(err, agterm.ErrNoSession) || (err == nil && !live) {
			continue
		}
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot check liveness of run %s for quota watch", run.IssueKey)
			continue
		}
		harness, err := w.d.Sessions.Harness(ctx, run.SessionID)
		if err != nil || harness != harnessAntigravity {
			continue
		}
		out = append(out, quotaTarget{sessionID: run.SessionID, run: run})
	}
	return out, nil
}

func (w *QuotaWatch) available(ctx context.Context, family string, now time.Time, fetched **antigravity.Quota) (bool, error) {
	w.mu.Lock()
	until, cached := w.nextCheck[family]
	w.mu.Unlock()
	if cached && now.Before(until) {
		return false, nil
	}
	if *fetched == nil {
		q, err := w.d.Usage(ctx)
		if err != nil {
			return false, err
		}
		*fetched = &q
	}
	ok, resetAt := (*fetched).Available(family)
	w.mu.Lock()
	defer w.mu.Unlock()
	if ok {
		delete(w.nextCheck, family)
		return true, nil
	}
	next := now.Add(quotaFallbackRecheck)
	if !resetAt.IsZero() {
		if candidate := resetAt.Add(quotaResetGrace); candidate.After(now) {
			next = candidate
		}
	}
	w.nextCheck[family] = next
	return false, nil
}

func (w *QuotaWatch) trackAndAllow(sessionID string, fp [sha256.Size]byte, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	entry, exists := w.seen[sessionID]
	if !exists || entry.fingerprint != fp {
		w.seen[sessionID] = quotaEntry{fingerprint: fp}
		return true
	}
	return entry.wokeAt.IsZero() || now.Sub(entry.wokeAt) >= quotaWakeCooldown
}

func (w *QuotaWatch) markWoken(sessionID string, fp [sha256.Size]byte, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen[sessionID] = quotaEntry{fingerprint: fp, wokeAt: now}
}

func (w *QuotaWatch) clearSeen(sessionID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.seen, sessionID)
}

func (w *QuotaWatch) pruneSeen(active map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id := range w.seen {
		if !active[id] {
			delete(w.seen, id)
		}
	}
}
