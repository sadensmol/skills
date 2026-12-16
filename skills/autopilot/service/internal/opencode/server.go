package opencode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	serverReadyWait = time.Minute
	serverReadyPoll = 50 * time.Millisecond
	serverStopWait  = 3 * time.Second
	maxAddressLine  = 4096
	maxErrorTail    = 2048
)

// StartServer starts `opencode serve --stdio --port 0`, the private server that `opencode --standalone` starts. The
// server prints its address as the first line of its stdout and ends when its stdin closes. Its stdout and stderr go
// to unlinked files: a write never blocks the server and needs no reader after this process became the terminal, and
// the files grow only by what the server prints there.
func StartServer(ctx context.Context, env []string) (Server, error) {
	out, err := unlinkedFile("out")
	if err != nil {
		return Server{}, err
	}
	defer out.Close()
	errs, err := unlinkedFile("err")
	if err != nil {
		return Server{}, err
	}
	defer errs.Close()
	stdin, lease, err := os.Pipe()
	if err != nil {
		return Server{}, fmt.Errorf("cannot make the server lease: %w", err)
	}
	cmd := exec.Command("opencode", "serve", "--stdio", "--port", "0")
	cmd.Env = env
	cmd.Stdin = stdin
	cmd.Stdout = out
	cmd.Stderr = errs
	err = cmd.Start()
	stdin.Close()
	if err != nil {
		lease.Close()
		return Server{}, fmt.Errorf("cannot run opencode serve: %w", err)
	}
	exited := make(chan struct{})
	var stopping atomic.Bool
	go func() {
		// a server that ends on its own before the terminal takes over is a fault; one that Stop ended is not
		if err := cmd.Wait(); err != nil && !stopping.Load() {
			fmt.Fprintf(os.Stderr, "autopilot opencode: the private server ended: %v\n", err)
		}
		close(exited)
	}()
	stop := func() {
		stopping.Store(true)
		lease.Close()
		select {
		case <-exited:
		case <-time.After(serverStopWait):
			if err := cmd.Process.Kill(); err != nil {
				fmt.Fprintf(os.Stderr, "autopilot opencode: cannot end the private server: %v\n", err)
			}
		}
	}
	address, err := serverAddress(ctx, out, exited)
	if err != nil {
		stop()
		if tail := lastLines(errs); tail != "" {
			return Server{}, fmt.Errorf("%w; its stderr ends with: %s", err, tail)
		}
		return Server{}, err
	}
	return Server{URL: address, Lease: lease, Stop: stop}, nil
}

// serverAddress waits for the first line of the server's output: `{"url":"http://127.0.0.1:<port>"}`.
func serverAddress(ctx context.Context, out *os.File, exited <-chan struct{}) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, serverReadyWait)
	defer cancel()
	for {
		if line, ok := firstLine(out); ok {
			var ready struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal([]byte(line), &ready); err != nil || ready.URL == "" {
				return "", fmt.Errorf("the private server did not report its address: %q", line)
			}
			return ready.URL, nil
		}
		select {
		case <-exited:
			return "", errors.New("the private server exited before it reported its address")
		case <-ctx.Done():
			return "", fmt.Errorf("the private server did not report its address: %w", ctx.Err())
		case <-time.After(serverReadyPoll):
		}
	}
}

// unlinkedFile is an open file with no name: it goes when its last holder closes it.
func unlinkedFile(kind string) (*os.File, error) {
	f, err := os.CreateTemp("", fmt.Sprintf("autopilot-opencode-*.%s", kind))
	if err != nil {
		return nil, fmt.Errorf("cannot make the server %s file: %w", kind, err)
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, fmt.Errorf("cannot unlink the server %s file: %w", kind, err)
	}
	return f, nil
}

func firstLine(f *os.File) (string, bool) {
	line, err := bufio.NewReader(io.NewSectionReader(f, 0, maxAddressLine)).ReadString('\n')
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(line), true
}

// lastLines is the end of what the server wrote to f, on one line.
func lastLines(f *os.File) string {
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := max(info.Size()-maxErrorTail, 0)
	data, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(string(data)), " ")
}

// Exec replaces this process with the terminal. The terminal inherits the lease, so the private server lives
// exactly as long as the terminal: the pane closes, the terminal ends, the server's stdin closes.
func Exec(argv, env []string, lease *os.File) error {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return fmt.Errorf("cannot find %s: %w", argv[0], err)
	}
	if _, err := unix.FcntlInt(lease.Fd(), unix.F_SETFD, 0); err != nil {
		return fmt.Errorf("cannot hand the server lease to the terminal: %w", err)
	}
	return syscall.Exec(path, argv, env)
}
