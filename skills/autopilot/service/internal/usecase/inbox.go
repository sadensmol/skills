package usecase

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/agterm"
)

const (
	// inboxWakeAfter is how long a line waits for a session with no waiter before the service types a wake line.
	inboxWakeAfter = time.Minute
	// inboxWakeAgain is the pause between two wake lines for the same session.
	inboxWakeAgain = 5 * time.Minute
	// inboxRecheck bounds a wait with no signal, so a line that arrives in another way is still seen.
	inboxRecheck = 5 * time.Second
	// controlTarget is the waiter target of the control room; a run's target is its issue key.
	controlTarget = "control"
	// controlWakeLine starts the waiter of a control room that has none.
	controlWakeLine = "autopilot inbox: lines wait for the control room. Run `autopilot inbox wait` as a background shell " +
		"with no timeout, handle the line it prints, then start it again (control-room.md, Inbox)."
	// runWakeLine starts the waiter of a run session that has none.
	runWakeLine = "autopilot inbox %[1]s: lines wait for this run. Run `autopilot inbox wait --run %[1]s` as a background " +
		"shell with no timeout, handle the lines it prints, then start it again (run.md, Inbox)."
)

// waitRoom wakes the waiters of an inbox when a line arrives, and knows which targets have a waiter now.
type waitRoom struct {
	mu      sync.Mutex
	changed chan struct{}
	waiting map[string]int
}

func newWaitRoom() *waitRoom {
	return &waitRoom{changed: make(chan struct{}), waiting: map[string]int{}}
}

// notify wakes every waiter, so each one looks at its inbox again.
func (r *waitRoom) notify() {
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.changed)
	r.changed = make(chan struct{})
}

// enter records a waiter of the target until it leaves.
func (r *waitRoom) enter(target string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waiting[target]++
}

// next returns the channel that the next line closes.
func (r *waitRoom) next() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

func (r *waitRoom) leave(target string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waiting[target]--
	if r.waiting[target] <= 0 {
		delete(r.waiting, target)
	}
}

func (r *waitRoom) attached(target string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waiting[target] > 0
}

// take calls try until it finds a line, and waits for the next line between two calls, until the context ends. The
// waiter stays recorded from its first try to its return, so it never looks detached between two tries, and it
// takes the channel of the next line before each try, so a line that arrives during the try still wakes it.
func take[T any](ctx context.Context, r *waitRoom, target string, try func() (T, bool, error)) (T, error) {
	r.enter(target)
	defer r.leave(target)
	for {
		changed := r.next()
		value, found, err := try()
		if err != nil || found {
			return value, err
		}
		select {
		case <-ctx.Done():
			var none T
			return none, ctx.Err()
		case <-changed:
		case <-time.After(inboxRecheck):
		}
	}
}

// IWakeSessions reads and types into a session for the wake line of the inbox fallback.
type IWakeSessions interface {
	Text(ctx context.Context, sessionID string) (string, error)
	Type(ctx context.Context, sessionID, text string) error
}

// QuotaStop is an idle session whose last turn stopped on a provider quota limit.
type QuotaStop struct {
	SessionID string
	Limit     agterm.QuotaLimit
	// Model is the model of a run session; it is empty for the control room.
	Model string
}

// QuotaReady reports whether the quota limit a session stopped on has reset, so a wake line may be typed into it.
type QuotaReady func(ctx context.Context, stop QuotaStop) (bool, error)

type typeLineData struct {
	sessions   IWakeSessions
	sessionID  string
	line       string
	model      string
	quotaReady QuotaReady
}

// recheck immediately before typing: the session can become busy or acquire an owner draft after the caller's read.
func typeLine(ctx context.Context, d typeLineData) (bool, error) {
	screen, err := d.sessions.Text(ctx, d.sessionID)
	if err != nil {
		return false, err
	}
	if !agterm.Idle(screen) {
		log.Debug().Ctx(ctx).Msgf("session %s has no idle empty input: no wake line", d.sessionID)
		return false, nil
	}
	if limit, exhausted := agterm.QuotaExhausted(screen); exhausted && d.quotaReady != nil {
		ready, err := d.quotaReady(ctx, QuotaStop{SessionID: d.sessionID, Limit: limit, Model: d.model})
		if err != nil {
			return false, err
		}
		if !ready {
			log.Debug().Ctx(ctx).Msgf("session %s stopped on the %s quota limit, which has not reset: no wake line", d.sessionID, limit)
			return false, nil
		}
	}
	for _, keys := range []string{d.line, "\r"} {
		if err := d.sessions.Type(ctx, d.sessionID, keys); err != nil {
			return false, err
		}
	}
	return true, nil
}
