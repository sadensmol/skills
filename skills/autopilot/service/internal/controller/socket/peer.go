package socket

import (
	"net"

	"github.com/rs/zerolog/log"
)

// peerPID reads the process at the other end of a unix socket connection.
func peerPID(conn net.Conn) (int, bool) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, false
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		log.Debug().Err(err).Msg("cannot reach the socket of a connection")
		return 0, false
	}
	var pid int
	var peerErr error
	if err := raw.Control(func(fd uintptr) { pid, peerErr = peerOf(int(fd)) }); err != nil {
		log.Debug().Err(err).Msg("cannot read the socket of a connection")
		return 0, false
	}
	if peerErr != nil {
		log.Debug().Err(peerErr).Msg("cannot read the peer process of a connection")
		return 0, false
	}
	return pid, pid > 0
}
