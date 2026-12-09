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
	// controlSettle is how long a typed line has to turn the control room busy before the next line may follow.
	controlSettle = 10 * time.Second
	// controlMaxWait is how long a line waits for an idle control room at most; then it is typed anyway, and the
	// control room's own input queue keeps it.
	controlMaxWait = 2 * time.Minute
	// controlBusy is the agent status of a control room that works on a line.
	controlBusy = "active"
)

// IControlQueueSessions finds, reads and types into the control room session.
type IControlQueueSessions interface {
	SessionByName(ctx context.Context, workspace, name string) (string, error)
	State(ctx context.Context, sessionID string) (agterm.SessionState, error)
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
	// Tick is the pause between two looks at the control room.
	Tick time.Duration
	Now  func() time.Time
}

// ControlQueue hands lines to the control room one at a time, while it is idle, in project priority order: the line
// of a higher project goes first, and lines of the same priority go oldest first.
type ControlQueue struct {
	d       ControlQueueData
	mu      sync.Mutex
	pending []controlLine
	seq     int
	typedAt time.Time
}

type controlLine struct {
	project  string
	seq      int
	at       time.Time
	text     string
}

func NewControlQueue(d ControlQueueData) *ControlQueue {
	return &ControlQueue{d: d}
}

// Send queues a line of the project of a Slack channel for the control room, and types it at once when the control
// room is idle and no line of a higher priority waits. It fails only when the control room session does not exist.
func (q *ControlQueue) Send(ctx context.Context, project, line string) error {
	if _, err := q.d.Sessions.SessionByName(ctx, q.d.AgtermWorkspace, controlSession); err != nil {
		return fmt.Errorf("cannot find the control room session: %w", err)
	}
	q.mu.Lock()
	q.seq++
	q.pending = append(q.pending, controlLine{project: project, seq: q.seq, at: q.d.Now(), text: line})
	q.mu.Unlock()
	q.Pump(ctx)
	return nil
}

// Run looks at the control room each tick and types the next line once it is idle, until the context ends.
func (q *ControlQueue) Run(ctx context.Context) {
	ticker := time.NewTicker(q.d.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			q.Pump(ctx)
		}
	}
}

// Pump types the first line in priority order when the control room is idle, or when that line waited
// controlMaxWait.
func (q *ControlQueue) Pump(ctx context.Context) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 {
		return
	}
	priority := func(l controlLine) domain.ProjectPriority {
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
	now := q.d.Now()
	next := q.pending[0]
	overdue := now.Sub(next.at) >= controlMaxWait
	if !overdue && now.Sub(q.typedAt) < controlSettle {
		return
	}
	control, err := q.d.Sessions.SessionByName(ctx, q.d.AgtermWorkspace, controlSession)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot find the control room: %d line(s) wait", len(q.pending))
		return
	}
	if !overdue {
		state, err := q.d.Sessions.State(ctx, control)
		if err != nil && !errors.Is(err, agterm.ErrNoSession) {
			log.Warn().Ctx(ctx).Err(err).Msg("cannot read the state of the control room")
			return
		}
		if state.Status == controlBusy {
			return
		}
	}
	for _, keys := range []string{next.text, "\r"} {
		if err := q.d.Sessions.Type(ctx, control, keys); err != nil {
			log.Error().Ctx(ctx).Err(err).Msg("cannot type a line into the control room: it is typed again later")
			return
		}
	}
	q.pending = q.pending[1:]
	q.typedAt = now
}
