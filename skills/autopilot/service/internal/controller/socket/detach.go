package socket

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

var errRunEnded = errors.New("the run ended")

// detachedID names one step: the same verb, run, repo and SHA is the same step.
type detachedID struct {
	verb, key, repo, sha string
}

type detachedJob struct {
	done chan struct{}
	resp Response
}

// Detached keeps a red proof or a gate running when the session that asked for it dies. The next request for the
// same step joins the running one, or takes its stored answer once, so a restarted session never starts it again.
type Detached struct {
	base  context.Context
	runs  IPausedRuns
	every time.Duration
	mu    sync.Mutex
	jobs  map[detachedID]*detachedJob
}

// NewDetached runs the steps under base, so a service stop still ends them; every is how often a step checks that
// its run has not ended.
func NewDetached(base context.Context, runs IPausedRuns, every time.Duration) *Detached {
	return &Detached{base: base, runs: runs, every: every, jobs: map[detachedID]*detachedJob{}}
}

func (d *Detached) Wrap(next HandlerFunc) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		id := detachedID{verb: req.Verb, key: req.Key, repo: req.Repo, sha: req.SHA}
		job := d.job(ctx, id, req, next)
		select {
		case <-job.done:
			d.mu.Lock()
			if d.jobs[id] == job {
				delete(d.jobs, id)
			}
			d.mu.Unlock()
			return job.resp
		case <-ctx.Done():
			log.Info().Ctx(ctx).Msgf("the client of %s %s %s at %s left; the step goes on for the next request", req.Verb, req.Key, req.Repo, req.SHA)
			return Response{Code: CodeError, Error: fmt.Sprintf("the client left; the %s goes on: run it again to take its answer", req.Verb)}
		}
	}
}

// job returns the running or answered step, or starts it. A request for another SHA of the same repo drops the
// stored answer of the old SHA: that answer has no reader any more. A stored exit 76 is dropped too: the pause it
// reported may have ended, so the step goes through admission again.
func (d *Detached) job(ctx context.Context, id detachedID, req Request, next HandlerFunc) *detachedJob {
	d.mu.Lock()
	defer d.mu.Unlock()
	if job, ok := d.jobs[id]; ok {
		if !isDone(job) || job.resp.Code != CodePaused {
			return job
		}
		delete(d.jobs, id)
	}
	for other, job := range d.jobs {
		if other.verb == id.verb && other.key == id.key && other.repo == id.repo && isDone(job) {
			delete(d.jobs, other)
		}
	}
	job := &detachedJob{done: make(chan struct{})}
	d.jobs[id] = job
	stepCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stopOnBase := context.AfterFunc(d.base, func() { cancel(context.Cause(d.base)) })
	go d.watchRun(stepCtx, cancel, domain.IssueKey(req.Key))
	go func() {
		defer stopOnBase()
		resp := next(stepCtx, req)
		cancel(nil)
		job.resp = resp
		close(job.done)
	}()
	return job
}

// watchRun ends the step when its run ends: no session will read the answer of a cancelled or finished run.
func (d *Detached) watchRun(ctx context.Context, cancel context.CancelCauseFunc, key domain.IssueKey) {
	ticker := time.NewTicker(d.every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run, err := d.runs.FindByKey(ctx, key)
			if err != nil {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot check whether run %s ended during its step", key)
				continue
			}
			if !run.EndedAt.IsZero() {
				cancel(errRunEnded)
				return
			}
		}
	}
}

func isDone(job *detachedJob) bool {
	select {
	case <-job.done:
		return true
	default:
		return false
	}
}
