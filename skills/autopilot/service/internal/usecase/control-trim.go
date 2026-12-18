package usecase

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/agterm"
)

const (
	// trimTokens is the context size from which an idle control room compacts its conversation.
	trimTokens = 60_000
	// trimQuiet is how long the control room must be idle first, so a talk with the owner is not cut.
	trimQuiet = 2 * time.Minute
	// trimAgain is the pause between two compactions.
	trimAgain = 10 * time.Minute
	// openCodeCompact is the compaction command of OpenCode, which takes no text; agy's has the same name and is sent
	// the same way, since agy documents no text for it.
	openCodeCompact = "/compact"
	claudeCompact   = "/compact Keep only what is still open: this session is the autopilot control room, its running " +
		"background shells (the supervisor, the inbox waiter, a merge-fix), and each request or fault that is not finished. " +
		"Drop everything about finished ones."
)

// trimState is what the queue knows about the size of the control room's conversation.
type trimState struct {
	// session is the Claude Code session or the agy conversation of the control room's waiter; empty in OpenCode.
	session   string
	idleSince time.Time
	at        time.Time
}

// Attend records the Claude Code session or the agy conversation that the control room's waiter runs in.
func (q *ControlQueue) Attend(session string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.trim.session = session
}

// Trim compacts the conversation of a control room that finished its lines and whose context is large, so a new
// request does not carry the old ones. An open line, a running turn or the owner's draft holds it.
func (q *ControlQueue) Trim(ctx context.Context) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.d.Now()
	control, screen, idle := q.idleRoom(ctx)
	if !idle {
		q.trim.idleSince = time.Time{}
		return
	}
	if q.trim.idleSince.IsZero() {
		q.trim.idleSince = now
	}
	if now.Sub(q.trim.idleSince) < trimQuiet || (!q.trim.at.IsZero() && now.Sub(q.trim.at) < trimAgain) {
		return
	}
	line := openCodeCompact
	tokens, openCode := agterm.OpenCodeTokens(screen)
	if !openCode {
		read := q.d.ClaudeTokens
		if agterm.AntigravityScreen(screen) {
			read = q.d.AntigravityTokens
		} else {
			line = claudeCompact
		}
		if read == nil {
			return
		}
		var err error
		if tokens, err = read(q.trim.session); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msg("cannot read the context size of the control room")
			return
		}
	}
	if tokens < trimTokens {
		return
	}
	typed, err := typeLine(ctx, typeLineData{
		sessions:   q.d.Sessions,
		sessionID:  control,
		line:       line,
		quotaReady: q.d.QuotaReady,
	})
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("cannot compact the control room")
		return
	}
	if typed {
		log.Info().Ctx(ctx).Msgf("compacted the control room: its context had %d tokens", tokens)
		q.trim.at = now
	}
}

// idleRoom returns the control room and its screen when it waits for a line with nothing to do.
func (q *ControlQueue) idleRoom(ctx context.Context) (string, string, bool) {
	if len(q.pending) > 0 || !q.room.attached(controlTarget) {
		return "", "", false
	}
	control, err := q.d.Sessions.SessionByName(ctx, q.d.AgtermWorkspace, controlSession)
	if err != nil {
		return "", "", false
	}
	state, err := q.d.Sessions.State(ctx, control)
	if err != nil || state.Status == controlBusy {
		return "", "", false
	}
	screen, err := q.d.Sessions.Text(ctx, control)
	if err != nil {
		return "", "", false
	}
	return control, screen, agterm.Idle(screen)
}
