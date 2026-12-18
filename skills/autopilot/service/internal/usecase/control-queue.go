package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	// controlBusy is the agent status of a control room that works on a line.
	controlBusy = "active"
	// busyWait is how long a line with no waiter waits for the end of a turn; after it the wake line goes into the
	// turn, since a long turn would hold the owner's messages.
	busyWait = 3 * time.Minute
)

// IControlQueueSessions finds the control room session, and reads and types into it for the wake line.
type IControlQueueSessions interface {
	SessionByName(ctx context.Context, workspace, name string) (string, error)
	State(ctx context.Context, sessionID string) (agterm.SessionState, error)
	Text(ctx context.Context, sessionID string) (string, error)
	Type(ctx context.Context, sessionID, text string) error
}

// IControlProjects reads the live priority of a project by its Slack channel.
type IControlProjects interface {
	Project(channel string) (config.ProjectLoad, bool)
}

type ControlQueueData struct {
	AgtermWorkspace string
	Sessions        IControlQueueSessions
	Projects        IControlProjects
	// ClaudeTokens reads the context size of a Claude Code session.
	ClaudeTokens func(session string) (int, error)
	// AntigravityTokens reads the context size of an agy conversation; nil leaves an agy control room as it is.
	AntigravityTokens func(conversation string) (int, error)
	// QuotaReady checks whether Antigravity quota has reset before typing into a 429-stopped control room.
	QuotaReady func(ctx context.Context, model string) (bool, error)
	// Tick is the pause between two looks for lines that wait with no waiter.
	Tick time.Duration
	Now  func() time.Time
}

// ControlQueue keeps the lines for the control room until its waiter (`autopilot inbox wait`) takes them, one at a
// time, in project priority order: the line of a higher project goes first, and lines of the same priority go oldest
// first. The service never types a line into the control room: the owner types in the same input.
type ControlQueue struct {
	d       ControlQueueData
	mu      sync.Mutex
	pending []controlLine
	seq     int
	room    *waitRoom
	wokeAt  time.Time
	trim    trimState
}

type controlLine struct {
	project string
	seq     int
	at      time.Time
	text    string
}

func NewControlQueue(d ControlQueueData) *ControlQueue {
	return &ControlQueue{d: d, room: newWaitRoom()}
}

// Send queues a line of the project of a Slack channel for the control room and wakes its waiter. It fails only when
// the control room session does not exist. A line that waits already is not queued twice.
func (q *ControlQueue) Send(ctx context.Context, project, line string) error {
	if _, err := q.d.Sessions.SessionByName(ctx, q.d.AgtermWorkspace, controlSession); err != nil {
		return fmt.Errorf("cannot find the control room session: %w", err)
	}
	q.mu.Lock()
	if slices.ContainsFunc(q.pending, func(l controlLine) bool { return l.text == line }) {
		q.mu.Unlock()
		return nil
	}
	q.seq++
	q.pending = append(q.pending, controlLine{project: project, seq: q.seq, at: q.d.Now(), text: line})
	q.mu.Unlock()
	q.room.notify()
	return nil
}

// Take waits for the next line in priority order and removes it from the queue, until the context ends.
func (q *ControlQueue) Take(ctx context.Context) (string, error) {
	return take(ctx, q.room, controlTarget, func() (string, bool, error) {
		q.mu.Lock()
		defer q.mu.Unlock()
		if len(q.pending) == 0 {
			return "", false, nil
		}
		q.sort()
		next := q.pending[0]
		q.pending = q.pending[1:]
		return next.text, true, nil
	})
}

func (q *ControlQueue) sort() {
	priority := func(l controlLine) domain.ProjectPriority {
		if q.d.Projects == nil || l.project == "" {
			return domain.ProjectNormal
		}
		load, _ := q.d.Projects.Project(l.project)
		return load.Priority
	}
	slices.SortStableFunc(q.pending, func(a, b controlLine) int {
		pa, pb := priority(a), priority(b)
		switch {
		case pa.Before(pb):
			return -1
		case pb.Before(pa):
			return 1
		}
		return a.seq - b.seq
	})
}

// Run looks each tick for lines that wait with no waiter, until the context ends.
func (q *ControlQueue) Run(ctx context.Context) {
	ticker := time.NewTicker(q.d.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			q.Pump(ctx)
			q.Trim(ctx)
		}
	}
}

// Pump types the wake line into an idle control room whose oldest line waited inboxWakeAfter with no waiter: a control
// room that started before the inbox, or that forgot to start its waiter again. The owner's draft holds it.
func (q *ControlQueue) Pump(ctx context.Context) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 || q.room.attached(controlTarget) {
		return
	}
	now := q.d.Now()
	oldest := slices.MinFunc(q.pending, func(a, b controlLine) int { return a.at.Compare(b.at) })
	if now.Sub(oldest.at) < inboxWakeAfter || (!q.wokeAt.IsZero() && now.Sub(q.wokeAt) < inboxWakeAgain) {
		return
	}
	control, err := q.d.Sessions.SessionByName(ctx, q.d.AgtermWorkspace, controlSession)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot find the control room: %d line(s) wait", len(q.pending))
		return
	}
	state, err := q.d.Sessions.State(ctx, control)
	if err != nil && !errors.Is(err, agterm.ErrNoSession) {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot read the state of the control room")
		return
	}
	if state.Status == controlBusy && now.Sub(oldest.at) < busyWait {
		return
	}
	woke, err := typeLine(ctx, typeLineData{
		sessions:   q.d.Sessions,
		sessionID:  control,
		line:       controlWakeLine,
		quotaReady: q.d.QuotaReady,
	})
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("cannot type the wake line into the control room")
		return
	}
	if woke {
		log.Warn().Ctx(ctx).Msgf("the control room has no inbox waiter: typed the wake line, %d line(s) wait", len(q.pending))
		q.wokeAt = now
	}
}
