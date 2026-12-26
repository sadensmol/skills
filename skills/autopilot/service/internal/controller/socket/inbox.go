package socket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// IControlInbox holds the lines for the control room.
type IControlInbox interface {
	Take(ctx context.Context) (string, error)
	// Attend records the Claude Code session or the agy conversation that waits for the lines; empty in OpenCode.
	Attend(session string)
	Send(ctx context.Context, project, line string) error
}

// IRunInbox holds the lines for the run sessions.
type IRunInbox interface {
	Take(ctx context.Context, key domain.IssueKey) (string, error)
}

// IRunDeliverer puts a line into a run's inbox, and starts its session again when it is gone.
type IRunDeliverer interface {
	Deliver(ctx context.Context, key domain.IssueKey, line string) error
}

// IFaultRuns finds the run that reports a fault.
type IFaultRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
}

// NewInboxHandler waits for the next line of the control room, or for the lines of the run in req.Key, and answers with
// them. A wait that ends with no line, because the client or the service went away, answers CodePending: the waiter
// asks again.
func NewInboxHandler(control IControlInbox, runs IRunInbox) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		var (
			lines string
			err   error
		)
		if req.Key == "" {
			control.Attend(req.Session)
			lines, err = control.Take(ctx)
		} else {
			lines, err = runs.Take(ctx, domain.IssueKey(req.Key))
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Response{Code: CodePending}
		}
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("inbox: %v", err)}
		}
		return Response{Output: lines}
	}
}

// NewFaultHandler hands a fault of a run, one that only the service side can fix, to the control room's inbox.
func NewFaultHandler(runs IFaultRuns, control IControlInbox) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		run, err := runs.FindByKey(ctx, domain.IssueKey(req.Key))
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("fault %s: %v", req.Key, err)}
		}
		if err := control.Send(ctx, run.Product, fmt.Sprintf("autopilot fault %s: %s", req.Key, req.Text)); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("fault %s: %v", req.Key, err)}
		}
		return Response{Output: "the control room has the fault"}
	}
}

// IHostWaitOpener records the host wait of a run.
type IHostWaitOpener interface {
	Open(ctx context.Context, key domain.IssueKey, request string, now time.Time) error
}

// IHostWaitEnder ends the host wait of a run.
type IHostWaitEnder interface {
	End(ctx context.Context, key domain.IssueKey) error
}

// NewHostWaitHandler records that an active run waits for the host request the control room sent for it.
func NewHostWaitHandler(runs IFaultRuns, waits IHostWaitOpener, now func() time.Time) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		key := domain.IssueKey(req.Key)
		run, err := runs.FindByKey(ctx, key)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("host-wait %s: %v", req.Key, err)}
		}
		if !run.EndedAt.IsZero() {
			return Response{Code: CodeError, Error: fmt.Sprintf("host-wait %s: the run has ended", req.Key)}
		}
		if err := waits.Open(ctx, key, req.Text, now()); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("host-wait %s: %v", req.Key, err)}
		}
		return Response{Output: fmt.Sprintf("the host wait of %s is open; the next autopilot tell %s closes it", req.Key, req.Key)}
	}
}

// NewTellHandler hands the control room's line to a run session's inbox: what it changed, so the run goes on. The
// line also ends the run's host wait.
func NewTellHandler(runs IRunDeliverer, waits IHostWaitEnder) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		line := fmt.Sprintf("control room: %s; continue the run", req.Text)
		if err := runs.Deliver(ctx, domain.IssueKey(req.Key), line); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("tell %s: %v", req.Key, err)}
		}
		if err := waits.End(ctx, domain.IssueKey(req.Key)); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("tell %s: the run has the line, but its host wait is still open: %v", req.Key, err)}
		}
		return Response{Output: fmt.Sprintf("the run session of %s has the line", req.Key)}
	}
}
