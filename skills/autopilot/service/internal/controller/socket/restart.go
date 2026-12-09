package socket

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
)

// ITestHolder tells which test holds the device, if any.
type ITestHolder interface {
	Current() (domain.TestSlot, bool, error)
}

// NewRestartHandler refuses while an owner's test of this workspace runs, since serve stops the test as it exits.
// Otherwise it waits until no red proof or gate runs and starts none meanwhile, then calls restart. A restart that
// kills a running gate makes the run gate again.
func NewRestartHandler(steps *Steps, tests ITestHolder, workspace string, restart func()) HandlerFunc {
	return func(ctx context.Context, _ Request) Response {
		if err := ownerTest(tests, workspace); err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		if err := steps.Drain(ctx); err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		// a test that started during the drain stops too: check again
		if err := ownerTest(tests, workspace); err != nil {
			steps.Undrain()
			return Response{Code: CodeError, Error: err.Error()}
		}
		restart()
		return Response{Output: "restarting: no red proof or gate runs; serve exits and the supervisor starts it again"}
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
