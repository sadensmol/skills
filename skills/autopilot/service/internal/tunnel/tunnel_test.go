package tunnel_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/tunnel"
)

func fakeBin(t *testing.T, mode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("FAKE_CF_DIR", dir)
	t.Setenv("FAKE_CF_MODE", mode)
	bin, err := filepath.Abs(filepath.Join("testdata", "fake-cloudflared.sh"))
	require.NoError(t, err)
	return bin, dir
}

func TestOpen_ReturnsThePublicURLOfTheQuickTunnel(t *testing.T) {
	bin, dir := fakeBin(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	opened, err := tunnel.Open(ctx, bin, "http://127.0.0.1:18001", 5*time.Second)

	require.NoError(t, err)
	require.Equal(t, "https://brave-fox-12.trycloudflare.com", opened.URL)
	argv, err := os.ReadFile(filepath.Join(dir, "argv.log"))
	require.NoError(t, err)
	require.Equal(t, "tunnel --no-autoupdate --url http://127.0.0.1:18001", strings.TrimSpace(string(argv)))
}

func TestOpen_FailsWhenCloudflaredExitsWithoutAURL(t *testing.T) {
	bin, _ := fakeBin(t, "exit")

	_, err := tunnel.Open(context.Background(), bin, "http://127.0.0.1:18001", 5*time.Second)

	require.ErrorContains(t, err, "failed to request quick Tunnel")
}

func TestOpen_FailsWhenTheBinaryIsMissing(t *testing.T) {
	_, err := tunnel.Open(context.Background(), "/nonexistent/cloudflared", "http://127.0.0.1:18001", time.Second)

	require.Error(t, err)
}

func TestKeep_OpensTheTunnelAgainAfterARateLimit(t *testing.T) {
	bin, dir := fakeBin(t, "429once")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	urls := tunnel.NewURLs()

	urls.Keep(ctx, tunnel.Spec{Bin: bin, Name: "app", Origin: "http://127.0.0.1:8120", Path: "/play", Wait: 5 * time.Second, Retry: 10 * time.Millisecond, MaxRetry: 20 * time.Millisecond})

	require.Eventually(t, func() bool {
		u, ok := urls.Get("app")
		return ok && u == "https://brave-fox-12.trycloudflare.com/play"
	}, 5*time.Second, 10*time.Millisecond)
	argv, err := os.ReadFile(filepath.Join(dir, "argv.log"))
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(argv), "tunnel --no-autoupdate"))
}

func TestAwait_WaitsUntilTheTunnelOpens(t *testing.T) {
	bin, _ := fakeBin(t, "429once")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	urls := tunnel.NewURLs()
	urls.Keep(ctx, tunnel.Spec{Bin: bin, Name: "app", Origin: "http://127.0.0.1:8120", Wait: 5 * time.Second, Retry: 200 * time.Millisecond, MaxRetry: time.Second})

	urls.Await(ctx, "app")

	_, ok := urls.Get("app")
	require.True(t, ok)
}

func TestAwait_ReturnsAtOnceForATunnelThatIsNotKept(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tunnel.NewURLs().Await(ctx, "app")

	require.NoError(t, ctx.Err())
}

func TestURLs_HoldNothingBeforeTheTunnelOpens(t *testing.T) {
	_, ok := tunnel.NewURLs().Get("app")

	require.False(t, ok)
}
