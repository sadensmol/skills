package socket

import (
	"context"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// messagesPoll is the pause between two looks at the messages that hold a restart.
const messagesPoll = 100 * time.Millisecond

// ITestHolder tells which test holds the device, if any.
type ITestHolder interface {
	Current() (domain.TestSlot, bool, error)
}

// IUnansweredMessages counts the owner messages that a restart would lose.
type IUnansweredMessages interface {
	Unanswered() int
}

type RestartData struct {
	Steps     *Steps
	Tests     ITestHolder
	Messages  IUnansweredMessages
	Workspace string
	// Limit bounds the wait for the running steps and the unanswered messages.
	Limit   time.Duration
	Restart func()
}

// NewRestartHandler refuses while an owner's test of this workspace runs, since serve stops the test as it exits.
// Otherwise it waits until the owner's messages are answered and no red proof or gate runs, starts none meanwhile,
// then calls Restart. The wait lasts at most Limit: a long gate must not hold every other run, so the restart is
// called off and the refused runs go on.
func NewRestartHandler(d RestartData) HandlerFunc {
	return func(ctx context.Context, _ Request) Response {
		if err := ownerTest(d.Tests, d.Workspace); err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		drainCtx, cancel := context.WithTimeout(ctx, d.Limit)
		defer cancel()
		// before the drain: an answer can take minutes, and the gates go on meanwhile
		if err := messagesAnswered(drainCtx, d.Messages); err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		if err := d.Steps.Drain(drainCtx); err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("restart called off after %s: a red proof or gate still runs; try again later (%v)", d.Limit, err)}
		}
		// a message or a test that came during the drain is lost too: check again
		err := messagesAnswered(drainCtx, d.Messages)
		if err == nil {
			err = ownerTest(d.Tests, d.Workspace)
		}
		if err != nil {
			d.Steps.Undrain()
			return Response{Code: CodeError, Error: err.Error()}
		}
		d.Restart()
		return Response{Output: "restarting: no red proof or gate runs; serve exits and the supervisor starts it again"}
	}
}

func messagesAnswered(ctx context.Context, messages IUnansweredMessages) error {
	for {
		count := messages.Unanswered()
		if count == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("restart called off: it would lose %d owner message(s) that are read now or wait for the control room's answer; answer them first", count)
		case <-time.After(messagesPoll):
		}
	}
}

func ownerTest(tests ITestHolder, workspace string) error {
	slot, held, err := tests.Current()
	if err != nil {
		return fmt.Errorf("cannot read the test slot: %w", err)
	}
	if held && slot.Workspace == workspace {
		return fmt.Errorf("the owner tests %s on the device: a restart would stop the test, so restart after it ends", slot.Repo)
	}
	return nil
}
