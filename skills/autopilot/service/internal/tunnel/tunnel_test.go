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

	url, err := tunnel.Open(ctx, bin, "http://127.0.0.1:18001", 5*time.Second)

	require.NoError(t, err)
	require.Equal(t, "https://brave-fox-12.trycloudflare.com", url)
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
