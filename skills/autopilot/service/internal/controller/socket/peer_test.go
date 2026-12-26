package socket

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func connectedUnixPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	dir, err := os.MkdirTemp("", "peer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "s.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	client, err := net.DialUnix("unix", nil, listener.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	server, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server, client
}

func TestPeerPIDNamesOnlyAPeerProcessItCouldRead(t *testing.T) {
	// a connection whose peer process cannot be read must never get a peer identity for the approval guard
	cases := map[string]func(t *testing.T) net.Conn{
		"a connection that is not a unix socket": func(t *testing.T) net.Conn {
			server, client := net.Pipe()
			t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
			return server
		},
		"a unix connection with no socket": func(*testing.T) net.Conn { return &net.UnixConn{} },
		"a closed unix connection": func(t *testing.T) net.Conn {
			server, _ := connectedUnixPair(t)
			if err := server.Close(); err != nil {
				t.Fatal(err)
			}
			return server
		},
	}
	for name, conn := range cases {
		t.Run(name, func(t *testing.T) {
			if pid, ok := peerPID(conn(t)); ok {
				t.Errorf("peerPID = %d, true; want no peer", pid)
			}
		})
	}
	t.Run("a connected unix socket", func(t *testing.T) {
		server, _ := connectedUnixPair(t)

		pid, ok := peerPID(server)

		if !ok || pid != os.Getpid() {
			t.Errorf("peerPID = %d, %v; want the client process %d", pid, ok, os.Getpid())
		}
	})
}
