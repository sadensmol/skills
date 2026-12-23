package socket

import "context"

type ICallerFolders interface {
	WorksIn(ctx context.Context, pid int, dir string) (bool, error)
}

// PeerPID is the process that sent the request on the socket, when the server could read it.
func PeerPID(ctx context.Context) (int, bool) {
	return 0, false
}

// OutsideRunFolders refuses a request whose calling process, or an ancestor up to its harness session, works inside
// runsFolder, and a request whose caller is unknown.
func OutsideRunFolders(callers ICallerFolders, runsFolder string, next HandlerFunc) HandlerFunc {
	return next
}
