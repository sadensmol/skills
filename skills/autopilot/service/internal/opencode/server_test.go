package opencode_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/opencode"
)

// fakeOpenCode is an `opencode` that acts as `serve --stdio`: it records its arguments and password, prints its
// address, and ends when its stdin closes. As the terminal it records its arguments and the pid of its server,
// then waits for the file "release". Each record appears whole, so a reader never sees it half written.
const fakeOpenCode = `#!/bin/sh
record() { cat > "$FAKE_DIR/$1.tmp" && mv "$FAKE_DIR/$1.tmp" "$FAKE_DIR/$1"; }
if [ "$1" = serve ]; then
  printf '%s\n' "$@" | record server-args
  printf '%s' "$OPENCODE_PASSWORD" | record server-password
  [ -n "$FAKE_SILENT" ] && { echo 'error: no provider is signed in' >&2; exit 3; }
  echo '{"url":"http://127.0.0.1:4096"}'
  cat > /dev/null
  echo ended | record server-ended
  exit "${FAKE_EXIT:-0}"
fi
printf '%s\n' "$@" | record terminal-args
while [ ! -e "$FAKE_DIR/release" ]; do sleep 0.05; done
`

func fakeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "opencode"), []byte(fakeOpenCode), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)
	return dir
}

func waitFile(t *testing.T, path string) string {
	t.Helper()
	var data []byte
	require.Eventually(t, func() bool {
		var err error
		data, err = os.ReadFile(path)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "missing %s", path)
	return string(data)
}

func TestStartServer_ReportsTheAddressAndEndsWhenTheLeaseCloses(t *testing.T) {
	dir := fakeDir(t)

	server, err := opencode.StartServer(t.Context(), append(os.Environ(), "OPENCODE_PASSWORD=pw-1"))

	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:4096", server.URL)
	require.Equal(t, "serve\n--stdio\n--port\n0\n", waitFile(t, filepath.Join(dir, "server-args")))
	require.Equal(t, "pw-1", waitFile(t, filepath.Join(dir, "server-password")))
	require.NoFileExists(t, filepath.Join(dir, "server-ended"))
	require.NoError(t, server.Lease.Close())
	require.Equal(t, "ended\n", waitFile(t, filepath.Join(dir, "server-ended")))
}

func TestStartServer_ServerThatExitsWithoutAnAddressFails(t *testing.T) {
	fakeDir(t)
	t.Setenv("FAKE_SILENT", "1")

	_, err := opencode.StartServer(t.Context(), os.Environ())

	require.ErrorContains(t, err, "exited before it reported its address")
	require.ErrorContains(t, err, "error: no provider is signed in")
}

func TestStartServer_StopIsQuietWhenTheServerEndsWithAnError(t *testing.T) {
	fakeDir(t)
	t.Setenv("FAKE_EXIT", "1")
	read, write, err := os.Pipe()
	require.NoError(t, err)
	stderr := os.Stderr
	os.Stderr = write
	server, err := opencode.StartServer(t.Context(), os.Environ())
	require.NoError(t, err)

	server.Stop()

	os.Stderr = stderr
	require.NoError(t, write.Close())
	printed, err := io.ReadAll(read)
	require.NoError(t, err)
	require.Empty(t, string(printed))
}

// TestExec_TheServerLivesExactlyAsLongAsTheTerminal replaces a helper process with the fake terminal, as
// `autopilot opencode` does in a pane.
func TestExec_TheServerLivesExactlyAsLongAsTheTerminal(t *testing.T) {
	if os.Getenv("OPENCODE_EXEC_HELPER") == "1" {
		server, err := opencode.StartServer(context.Background(), os.Environ())
		if err == nil {
			err = opencode.Exec([]string{"opencode", "--server", server.URL, "--auto", "--session", "ses_1"}, os.Environ(), server.Lease)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(10)
	}
	dir := fakeDir(t)
	helper := exec.Command(os.Args[0], "-test.run=^TestExec_TheServerLivesExactlyAsLongAsTheTerminal$")
	helper.Env = append(os.Environ(), "OPENCODE_EXEC_HELPER=1")
	require.NoError(t, helper.Start())
	// a failed check must not leave the fake terminal waiting
	t.Cleanup(func() {
		if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
			t.Log(err)
		}
	})

	args := waitFile(t, filepath.Join(dir, "terminal-args"))

	require.Equal(t, "--server\nhttp://127.0.0.1:4096\n--auto\n--session\nses_1\n", args)
	// proving that something did NOT happen needs a pause: the server must outlive this moment
	time.Sleep(300 * time.Millisecond)
	require.NoFileExists(t, filepath.Join(dir, "server-ended"), "the server ended while its terminal lives")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "release"), nil, 0o600))
	require.NoError(t, helper.Wait())
	require.Equal(t, "ended\n", waitFile(t, filepath.Join(dir, "server-ended")))
}
