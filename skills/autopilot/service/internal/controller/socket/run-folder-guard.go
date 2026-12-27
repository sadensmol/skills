package socket

import (
	"context"
	"fmt"

	"github.com/rs/zerolog/log"
)

type ICallerFolders interface {
	WorksIn(ctx context.Context, pid int, dir string) (bool, error)
}

type peerKey struct{}

func withPeerPID(ctx context.Context, pid int) context.Context {
	return context.WithValue(ctx, peerKey{}, pid)
}

// PeerPID is the process that sent the request on the socket, when the server could read it.
func PeerPID(ctx context.Context) (int, bool) {
	pid, ok := ctx.Value(peerKey{}).(int)
	return pid, ok && pid > 0
}

// OutsideRunFolders refuses a request whose calling process, or an ancestor up to its harness session, works inside
// runsFolder, and a request whose caller or its harness session is unknown.
func OutsideRunFolders(callers ICallerFolders, runsFolder string, next HandlerFunc) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		pid, ok := PeerPID(ctx)
		if !ok {
			return Response{Code: CodeError, Error: fmt.Sprintf("%s refused: the service cannot tell which process asked; only the control room records an approval", req.Verb)}
		}
		inRun, err := callers.WorksIn(ctx, pid, runsFolder)
		if err != nil {
			return Response{Code: CodeError, Error: fmt.Sprintf("%s refused: cannot check the calling process %d: %v", req.Verb, pid, err)}
		}
		if inRun {
			log.Info().Ctx(ctx).Msgf("refused %s %s from process %d of a run worktree", req.Verb, req.Key, pid)
			return Response{Code: CodeError, Error: fmt.Sprintf("%s refused: the caller works in a run worktree; only the control room records an approval", req.Verb)}
		}
		return next(ctx, req)
	}
}
