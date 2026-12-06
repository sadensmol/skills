package socket

import "context"

// NewRestartHandler waits until no red proof or gate runs and starts none meanwhile, then calls restart. A restart
// that kills a running gate makes the run gate again.
func NewRestartHandler(steps *Steps, restart func()) HandlerFunc {
	return func(ctx context.Context, _ Request) Response {
		if err := steps.Drain(ctx); err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		restart()
		return Response{Output: "restarting: no red proof or gate runs; serve exits and the supervisor starts it again"}
	}
}
