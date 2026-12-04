package socket

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

var errStepStopped = errors.New("the QA lane was taken back")

// Steps holds the red proofs and gates that run now, so the resource watch can stop those of one run.
type Steps struct {
	mu      sync.Mutex
	running map[domain.IssueKey]map[*context.CancelCauseFunc]struct{}
}

func NewSteps() *Steps {
	return &Steps{running: map[domain.IssueKey]map[*context.CancelCauseFunc]struct{}{}}
}

// Running lists the runs whose red proof or gate runs now.
func (s *Steps) Running() []domain.IssueKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]domain.IssueKey, 0, len(s.running))
	for key := range s.running {
		keys = append(keys, key)
	}
	return keys
}

// Stop ends every red proof and gate of the run that runs now.
func (s *Steps) Stop(key domain.IssueKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for cancel := range s.running[key] {
		(*cancel)(errStepStopped)
	}
}

func (s *Steps) track(ctx context.Context, key domain.IssueKey) (context.Context, func()) {
	stepCtx, cancel := context.WithCancelCause(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[key] == nil {
		s.running[key] = map[*context.CancelCauseFunc]struct{}{}
	}
	s.running[key][&cancel] = struct{}{}
	return stepCtx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running[key], &cancel)
		if len(s.running[key]) == 0 {
			delete(s.running, key)
		}
		cancel(nil)
	}
}

// ILane is the QA lane: one QA or test step on the device at a time.
type ILane interface {
	Enter(ctx context.Context, key domain.IssueKey) (func(), error)
}

// QALane lets a move into phase qa, a red proof or a gate start only when the run gets the QA lane; a refused step
// answers CodePaused. A red proof or gate that the lane takes back later stops and answers CodePaused too, so the
// session ends its turn and the resume wakes it to run the step again.
func QALane(lane ILane, steps *Steps, runs IPausedRuns, lock IRunLock, now func() time.Time, next HandlerFunc) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Verb == VerbStatus && req.Phase != "qa" {
			return next(ctx, req)
		}
		key := domain.IssueKey(req.Key)
		release, err := lane.Enter(ctx, key)
		if errors.Is(err, usecase.ErrLaneBusy) {
			return Response{Code: CodePaused, Error: fmt.Sprintf(
				"run %s waits: %v. End the turn now; the service sends `autopilot resumed %s: continue the run` when the lane is free",
				key, err, key)}
		}
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		if req.Verb == VerbStatus {
			defer release()
			return next(ctx, req)
		}
		stepCtx, done := steps.track(ctx, key)
		release()
		defer done()
		resp := next(stepCtx, req)
		if !errors.Is(context.Cause(stepCtx), errStepStopped) || ctx.Err() != nil {
			return resp
		}
		if refused, ok := refuse(ctx, runs, lock, key, now); ok {
			return refused
		}
		return Response{Code: CodeError, Error: fmt.Sprintf("the %s of run %s was stopped for the QA lane, which is free again: run it again", req.Verb, key)}
	}
}
