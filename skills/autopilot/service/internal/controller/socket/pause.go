package socket

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

// IPausedRuns reads the pause of a run and records a refused step.
type IPausedRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	SetPauseHit(ctx context.Context, key domain.IssueKey, now time.Time) error
}

// stepPhases are the phases whose start is a step of a run: a paused run cannot move into them.
var stepPhases = []string{"planning", "implementing", "qa", "review"}

// IRunLock holds the lock of one run.
type IRunLock interface {
	LockRun(key domain.IssueKey) func()
}

type IPlanningStatus interface {
	MovePlanning(ctx context.Context, key domain.IssueKey) error
}

func PlanningStatus(planning IPlanningStatus, next HandlerFunc) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Verb != VerbStatus || req.Phase != "planning" {
			return next(ctx, req)
		}
		if err := planning.MovePlanning(ctx, domain.IssueKey(req.Key)); err != nil {
			if errors.Is(err, usecase.ErrLaneBusy) {
				return Response{Code: CodePaused, Error: err.Error()}
			}
			return Response{Code: CodeError, Error: err.Error()}
		}
		return Response{}
	}
}

// PauseGuard refuses the next step of a paused run with CodePaused: a red proof, a gate, or a move into a work
// phase. Any other request, and a request of a run it cannot read, goes to next.
func PauseGuard(runs IPausedRuns, lock IRunLock, now func() time.Time, next HandlerFunc) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Verb == VerbStatus && !slices.Contains(stepPhases, req.Phase) {
			return next(ctx, req)
		}
		key := domain.IssueKey(req.Key)
		if refused, ok := refuse(ctx, runs, lock, key, now); ok {
			return refused
		}
		return next(ctx, req)
	}
}

// refuse records the refused step under the run lock, so the resource watch cannot resume the run in between and
// miss the line that wakes its session.
func refuse(ctx context.Context, runs IPausedRuns, lock IRunLock, key domain.IssueKey, now func() time.Time) (Response, bool) {
	defer lock.LockRun(key)()
	run, err := runs.FindByKey(ctx, key)
	if err != nil || run.Pause == domain.PauseNone {
		return Response{}, false
	}
	// without the record no line wakes the session again, so the step goes on
	if err := runs.SetPauseHit(ctx, key, now()); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot record the refused step of paused run %s: the step goes on", key)
		return Response{}, false
	}
	return Response{Code: CodePaused, Error: fmt.Sprintf(
		"run %s is paused: the device is short of memory or CPU. End the turn now; the service sends "+
			"`autopilot resumed %s: continue the run` when the run goes on", key, key)}, true
}
