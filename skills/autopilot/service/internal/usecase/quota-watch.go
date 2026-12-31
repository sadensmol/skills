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
	// quotaUnknownResetHold holds the wake lines of a session whose limit has no readable reset time.
	quotaUnknownResetHold = time.Hour
	// quotaUnconfirmedHold marks a lane whose provider cannot confirm the limit a screen shows: briefly, as a guess.
	quotaUnconfirmedHold = 10 * time.Minute
	quotaMonthlyAlert     = "autopilot: the monthly Google AI plan allowance of OpenCode is used up. Runs and the control room on it are held until its estimated reset at %s."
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
	// OpenAIReset estimates when the used-up OpenAI plan usage limit resets.
	OpenAIReset func(ctx context.Context) (time.Time, error)
	// Alert tells the owner on a channel that reaches them even when the control room is on the used-up provider.
	Alert func(ctx context.Context, text string) error
	// Location is the owner's timezone, for the times in an alert; UTC when nil.
	Location *time.Location
	// MarkExhausted marks a provider lane exhausted in quota-cache.json; nil skips cache update.
	MarkExhausted func(ctx context.Context, lane string, resetAt time.Time) error
	// AutoSwitch tries to switch a quota-stopped run or auto-main to another healthy harness; returns true when switched.
	AutoSwitch func(ctx context.Context, key domain.IssueKey, reason string) (bool, error)
	Tick       time.Duration
	Now        func() time.Time
	Sleep      func(context.Context, time.Duration) error
}

type quotaEntry struct {
	fingerprint [sha256.Size]byte
	wokeAt      time.Time
	// marked is set once the stop of this fingerprint was marked and offered to the harness switch.
	marked bool
}

type quotaTarget struct {
	sessionID string
	control   bool
	run       domain.Run
	harness   string
	limit     agterm.QuotaLimit
	family    string
}

// QuotaWatch detects Antigravity sessions stopped on 429 quota exhaustion and wakes them once `agy usage --json`
// reports remaining quota again. It also holds the wake lines of OpenCode sessions stopped on a plan limit until the
// estimated reset of that limit.
type QuotaWatch struct {
	d         QuotaWatchData
	mu        sync.Mutex
	seen      map[string]quotaEntry
	nextCheck map[string]time.Time
	// holds is the estimated reset of the OpenCode limit each stopped session waits for.
	holds map[string]time.Time
	// alerted is the estimated reset the owner was last told of, per limit.
	alerted map[agterm.QuotaLimit]time.Time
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
		holds:     map[string]time.Time{},
		alerted:   map[agterm.QuotaLimit]time.Time{},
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

// Ready reports whether the quota limit a session stopped on has reset. Antigravity quota is read from agy, honoring
// the ResetAt+10s exhaustion cache. An OpenCode session is held until the estimated reset of its limit and is then
// released once; a session that stops on the limit again gets a new estimate.
func (w *QuotaWatch) Ready(ctx context.Context, stop QuotaStop) (bool, error) {
	now := w.d.Now()
	if stop.Limit == agterm.QuotaAntigravity {
		if w.d.Usage == nil {
			return true, nil
		}
		var fetched *antigravity.Quota
		return w.available(ctx, antigravity.QuotaFamily(stop.Model), now, &fetched)
	}
	w.mu.Lock()
	until, held := w.holds[stop.SessionID]
	if held && !now.Before(until) {
		delete(w.holds, stop.SessionID)
	}
	w.mu.Unlock()
	if held {
		return !now.Before(until), nil
	}
	until = w.estimateReset(ctx, stop.Limit, now)
	w.mu.Lock()
	w.holds[stop.SessionID] = until
	w.mu.Unlock()
	log.Info().Ctx(ctx).Msgf("session %s stopped on the %s quota limit: its wake lines wait until %s", stop.SessionID, stop.Limit, until.UTC().Format(time.RFC3339))
	return false, nil
}

func (w *QuotaWatch) estimateReset(ctx context.Context, limit agterm.QuotaLimit, now time.Time) time.Time {
	if limit == agterm.QuotaGoogleMonthly {
		utc := now.UTC()
		resetAt := time.Date(utc.Year(), utc.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		w.alertOnce(ctx, limit, fmt.Sprintf(quotaMonthlyAlert, resetAt.In(w.location()).Format("2006-01-02 15:04 MST")), resetAt)
		return resetAt.Add(quotaResetGrace)
	}
	if w.d.OpenAIReset == nil {
		return now.Add(quotaUnknownResetHold)
	}
	resetAt, err := w.d.OpenAIReset(ctx)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the reset of the OpenAI usage limit: holding for %s", quotaUnknownResetHold)
		return now.Add(quotaUnknownResetHold)
	}
	// a reset in the past means the read is stale: the session stopped on the limit after it
	if !resetAt.After(now) {
		return now.Add(quotaUnknownResetHold)
	}
	return resetAt.Add(quotaResetGrace)
}

// location is the owner's timezone.
func (w *QuotaWatch) location() *time.Location {
	if w.d.Location == nil {
		return time.UTC
	}
	return w.d.Location
}

// alertOnce tells the owner of a used-up limit once per estimated reset.
func (w *QuotaWatch) alertOnce(ctx context.Context, limit agterm.QuotaLimit, text string, resetAt time.Time) {
	if w.d.Alert == nil {
		return
	}
	w.mu.Lock()
	if w.alerted[limit].Equal(resetAt) {
		w.mu.Unlock()
		return
	}
	w.alerted[limit] = resetAt
	w.mu.Unlock()
	if err := w.d.Alert(ctx, text); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot tell the owner that the %s quota limit is used up", limit)
		w.mu.Lock()
		delete(w.alerted, limit)
		w.mu.Unlock()
	}
}

func (w *QuotaWatch) Tick(ctx context.Context) error {
	if w.d.Usage == nil && w.d.AutoSwitch == nil {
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
	var fetched *antigravity.Quota
	for _, c := range candidates {
		screen, err := w.d.Sessions.Text(ctx, c.sessionID)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot read screen of session %s for quota check", c.sessionID)
			continue
		}
		limit, isExhausted := agterm.QuotaExhausted(screen)
		if !isExhausted {
			w.clearSeen(c.sessionID)
			continue
		}
		c.limit = limit
		fpInput := agterm.AntigravityLastTurn(screen)
		if limit != agterm.QuotaAntigravity {
			fpInput = string(limit) + ":" + screen[max(0, len(screen)-400):]
		}
		fp := sha256.Sum256([]byte(fpInput))
		if !w.trackAndAllow(c.sessionID, fp, now) {
			continue
		}
		if limit == agterm.QuotaAntigravity {
			model := c.run.Model
			if model == "" {
				lines := strings.Split(strings.TrimRight(screen, " \n"), "\n")
				model = strings.TrimSpace(lines[len(lines)-1])
			}
			c.family = antigravity.QuotaFamily(model)
		}
		if w.firstSight(c.sessionID, fp) && w.markAndSwitch(ctx, c, now, &fetched) {
			w.markWoken(c.sessionID, fp, now)
			continue
		}
		if limit == agterm.QuotaAntigravity {
			exhausted = append(exhausted, c)
		}
	}
	if len(exhausted) == 0 || w.d.Usage == nil {
		return nil
	}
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

// markAndSwitch handles a quota stop the watch sees for the first time. The screen is the session's text, so only
// the provider confirms the limit: a confirmed one marks its lane until the reset and may switch the session's
// harness; an unconfirmed one marks the lane briefly and switches nothing; a refuted one does neither. It reports
// whether the session moved to another harness.
func (w *QuotaWatch) markAndSwitch(ctx context.Context, c quotaTarget, now time.Time, fetched **antigravity.Quota) bool {
	resetAt, proof := w.confirmExhausted(ctx, c, now, fetched)
	if proof == quotaRefuted {
		log.Info().Ctx(ctx).Msgf("session %s shows the %s quota error, but the provider reports quota left: no mark, no switch", c.sessionID, c.limit)
		return false
	}
	if proof == quotaUnconfirmed {
		resetAt = now.Add(quotaUnconfirmedHold)
	}
	if lane := quotaLaneForLimit(c.limit); w.d.MarkExhausted != nil && lane != "" {
		if err := w.d.MarkExhausted(ctx, lane, resetAt); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot mark lane %s exhausted in quota cache", lane)
		}
	}
	if proof != quotaConfirmed || w.d.AutoSwitch == nil {
		return false
	}
	key := c.run.IssueKey
	if c.control {
		key = domain.ControlRoomKey
	}
	switched, err := w.d.AutoSwitch(ctx, key, fmt.Sprintf("%s quota exhausted", c.limit))
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("auto-switch on %s quota exhaustion failed for %s", c.limit, key)
		return false
	}
	if switched {
		log.Info().Ctx(ctx).Msgf("quota exhaustion (%s): switched %s to another healthy harness", c.limit, key)
	}
	return switched
}

type quotaProof int

const (
	quotaUnconfirmed quotaProof = iota
	quotaConfirmed
	quotaRefuted
)

// confirmExhausted asks the provider whether the limit a screen shows is used up, and when it resets: agy usage for
// Antigravity, the OpenAI usage reset for OpenCode. The monthly Google allowance has no such source; its error row
// of the OpenCode turn is the proof. One agy usage read serves the whole tick.
func (w *QuotaWatch) confirmExhausted(ctx context.Context, c quotaTarget, now time.Time, fetched **antigravity.Quota) (time.Time, quotaProof) {
	switch c.limit {
	case agterm.QuotaAntigravity:
		if w.d.Usage == nil {
			return time.Time{}, quotaUnconfirmed
		}
		if *fetched == nil {
			q, err := w.d.Usage(ctx)
			if err != nil {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot confirm the antigravity quota of session %s", c.sessionID)
				return time.Time{}, quotaUnconfirmed
			}
			*fetched = &q
		}
		ok, resetAt := (*fetched).Available(c.family)
		if ok {
			return time.Time{}, quotaRefuted
		}
		if resetAt.IsZero() {
			return now.Add(time.Hour), quotaConfirmed
		}
		return resetAt.Add(quotaResetGrace), quotaConfirmed
	case agterm.QuotaOpenAIUsage:
		if w.d.OpenAIReset == nil {
			return time.Time{}, quotaUnconfirmed
		}
		resetAt, err := w.d.OpenAIReset(ctx)
		if err != nil || !resetAt.After(now) {
			return time.Time{}, quotaUnconfirmed
		}
		return resetAt.Add(quotaResetGrace), quotaConfirmed
	case agterm.QuotaGoogleMonthly:
		return w.estimateReset(ctx, c.limit, now), quotaConfirmed
	default:
		return time.Time{}, quotaUnconfirmed
	}
}

func quotaLaneForLimit(limit agterm.QuotaLimit) string {
	switch limit {
	case agterm.QuotaAntigravity:
		return "antigravity/google"
	case agterm.QuotaOpenAIUsage:
		return "opencode/openai"
	case agterm.QuotaGoogleMonthly:
		return "opencode/google-ai-plan"
	default:
		return ""
	}
}

func (w *QuotaWatch) candidates(ctx context.Context) ([]quotaTarget, error) {
	var out []quotaTarget
	if w.d.Control != nil {
		if controlID, err := w.d.Sessions.SessionByName(ctx, w.d.AgtermWorkspace, controlSession); err == nil {
			if harness, err := w.d.Sessions.Harness(ctx, controlID); err == nil {
				out = append(out, quotaTarget{sessionID: controlID, control: true, harness: harness})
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
		if run.Harness != "" && run.Harness != harnessAntigravity && run.Harness != harnessOpenCode {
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
		if err != nil || (harness != harnessAntigravity && harness != harnessOpenCode) {
			continue
		}
		out = append(out, quotaTarget{sessionID: run.SessionID, run: run, harness: harness})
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
	w.seen[sessionID] = quotaEntry{fingerprint: fp, wokeAt: now, marked: true}
}

// firstSight reports whether the stop of this fingerprint is new, and records that it is not new any more.
func (w *QuotaWatch) firstSight(sessionID string, fp [sha256.Size]byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	entry := w.seen[sessionID]
	if entry.fingerprint == fp && entry.marked {
		return false
	}
	w.seen[sessionID] = quotaEntry{fingerprint: fp, wokeAt: entry.wokeAt, marked: true}
	return true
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
