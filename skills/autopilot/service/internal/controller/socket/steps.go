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

// Steps holds the red proofs and gates that run now, so the resource watch can stop those of one run, and a
// restart can wait for them.
type Steps struct {
	mu      sync.Mutex
	running map[domain.IssueKey]map[*context.CancelCauseFunc]struct{}
	// drains counts the restarts that wait; while one waits, no new red proof or gate starts.
	drains int
	idle   chan struct{}
	// refused holds the runs whose step a drain refused; a drain that ends with no restart resumes them.
	refused map[domain.IssueKey]struct{}
	resume  func([]domain.IssueKey)
	// paused holds the time of each run's last gate or red answer when that answer was exit 76.
	paused map[domain.IssueKey]time.Time
}

// OnCalledOff sets what resumes the runs whose step a drain refused, when the drain ends with no restart.
func (s *Steps) OnCalledOff(resume func([]domain.IssueKey)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resume = resume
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

// Drain stops new red proofs and gates and waits until none runs. A drain that ends with ctx lets them start again.
func (s *Steps) Drain(ctx context.Context) error {
	s.mu.Lock()
	s.drains++
	if len(s.running) == 0 {
		s.mu.Unlock()
		return nil
	}
	if s.idle == nil {
		s.idle = make(chan struct{})
	}
	idle := s.idle
	s.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		s.Undrain()
		return fmt.Errorf("the wait for the running red proofs and gates ended: %w", ctx.Err())
	}
}

// Undrain ends a drain that did not lead to a restart, so red proofs and gates start again.
func (s *Steps) Undrain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drains == 0 {
		return
	}
	s.drains--
	if s.drains > 0 || len(s.refused) == 0 {
		return
	}
	keys := make([]domain.IssueKey, 0, len(s.refused))
	for key := range s.refused {
		keys = append(keys, key)
	}
	s.refused = nil
	if s.resume != nil {
		go s.resume(keys)
	}
}

// PausedAnswers lists the runs whose last gate or red answer was exit 76, with its time; runs whose step runs now
// or that a restart drain refused are left out.
func (s *Steps) PausedAnswers() map[domain.IssueKey]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	notes := make(map[domain.IssueKey]time.Time, len(s.paused))
	for key, at := range s.paused {
		if _, running := s.running[key]; running {
			continue
		}
		if _, refused := s.refused[key]; refused {
			continue
		}
		notes[key] = at
	}
	return notes
}

// ForgetPausedAnswer drops the exit-76 note of the run when it is not newer than at.
func (s *Steps) ForgetPausedAnswer(key domain.IssueKey, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if noted, ok := s.paused[key]; ok && !noted.After(at) {
		delete(s.paused, key)
	}
}

// RecordPausedAnswers notes each exit-76 answer of a gate or red proof for its run, and drops the note on any
// other answer.
func RecordPausedAnswers(steps *Steps, now func() time.Time, next HandlerFunc) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		resp := next(ctx, req)
		key := domain.IssueKey(req.Key)
		steps.mu.Lock()
		defer steps.mu.Unlock()
		if resp.Code != CodePaused {
			delete(steps.paused, key)
			return resp
		}
		if steps.paused == nil {
			steps.paused = map[domain.IssueKey]time.Time{}
		}
		steps.paused[key] = now()
		return resp
	}
}

// track registers a step; it refuses one while a restart drains the steps.
func (s *Steps) track(ctx context.Context, key domain.IssueKey) (context.Context, func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drains > 0 {
		if s.refused == nil {
			s.refused = map[domain.IssueKey]struct{}{}
		}
		s.refused[key] = struct{}{}
		return nil, nil, false
	}
	stepCtx, cancel := context.WithCancelCause(ctx)
	if s.running[key] == nil {
		s.running[key] = map[*context.CancelCauseFunc]struct{}{}
	}
	s.running[key][&cancel] = struct{}{}
	stepCtx = domain.WithQAStep(stepCtx,key)
	return stepCtx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running[key], &cancel)
		if len(s.running[key]) == 0 {
			delete(s.running, key)
		}
		if len(s.running) == 0 && s.idle != nil {
			close(s.idle)
			s.idle = nil
		}
		cancel(nil)
	}, true
}

// ILane is the QA lane: one QA or test step on the device at a time.
type ILane interface {
	Enter(ctx context.Context, key domain.IssueKey) (func(), error)
}

type IProofRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
}

func InitialProofStage(status IStatus, runs IProofRuns, next HandlerFunc) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Verb != VerbRed {
			return next(ctx, req)
		}
		key := domain.IssueKey(req.Key)
		run, err := runs.FindByKey(ctx, key)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		if run.Phase != "planning" && !(run.Phase == "qa" && run.PreviousPhase == "planning") {
			return next(ctx, req)
		}
		repos, err := runs.Repos(ctx, key)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		for _, repo := range repos {
			if repo.Repo == req.Repo && repo.RedTestsSHA != "" {
				return next(ctx, req)
			}
		}
		if err := status.Move(ctx, key, "qa"); err != nil {
			if errors.Is(err, usecase.ErrLaneBusy) {
				return laneWait(key, err)
			}
			return Response{Code: CodeError, Error: err.Error()}
		}
		resp := next(ctx, req)
		if resp.Code == CodeOK {
			if err := status.Move(ctx, key, "planning"); err != nil {
				return Response{Code: CodeError, Error: err.Error()}
			}
		}
		return resp
	}
}

// a refused or stopped step answers CodePaused, so the session ends its turn and the resume wakes it to retry.
func QALane(lane ILane, steps *Steps, runs IPausedRuns, lock IRunLock, now func() time.Time, next HandlerFunc) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		if req.Verb == VerbStatus && req.Phase != "qa" {
			return PauseGuard(runs, lock, now, next)(ctx, req)
		}
		key := domain.IssueKey(req.Key)
		run, err := runs.FindByKey(ctx, key)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		if run.Pause.Frozen() || run.Pause.SessionClosed() {
			if refused, ok := refuse(ctx, runs, lock, key, now); ok { return refused }
			return Response{Code: CodeError, Error: "the protected QA wait changed; retry the request"}
		}
		var statusResponse Response
		if req.Verb == VerbStatus {
			statusResponse = next(ctx, req)
			if statusResponse.Code != CodeOK {
				return statusResponse
			}
			run, err := runs.FindByKey(ctx, key)
			if err != nil {
				return Response{Code: CodeError, Error: err.Error()}
			}
			if run.Phase != "qa" {
				return statusResponse
			}
		}
		release, err := lane.Enter(ctx, key)
		if errors.Is(err, usecase.ErrLaneBusy) {
			return laneWait(key, err)
		}
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		if req.Verb == VerbStatus {
			defer release()
			return statusResponse
		}
		stepCtx, done, ok := steps.track(ctx, key)
		release()
		if !ok {
			return Response{Code: CodePaused, Error: fmt.Sprintf(
				"run %s waits: the service restarts. End the turn now; the service sends `autopilot restarted %s: continue the run` when it is back",
				key, key)}
		}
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

// laneWait answers a step refused for the QA lane: the run is paused for the lane and the service resumes it.
func laneWait(key domain.IssueKey, err error) Response {
	return Response{Code: CodePaused, Error: fmt.Sprintf(
		"run %s waits: %v. End the turn now; the service sends `autopilot resumed %s: continue the run` when the lane is free",
		key, err, key)}
}
