package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/repository"
)

func TestServe_SecondServeOnTheSameFolderExitsAlreadyRunningBeforeTouchingTheStore(t *testing.T) {
	// the unix socket path limit is 103 bytes on macOS, so the base is short
	root, err := os.MkdirTemp("", "ap")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	settings := filepath.Join(root, ".workspace", "autopilot")
	if err := os.MkdirAll(filepath.Join(root, ".workspace", "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(settings, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(settings, "config.yaml"): "owner:\n  slack_user_id: U0ABC\nservice:\n  source_dir: /src\n",
		filepath.Join(settings, "secrets.env"): "SLACK_APP_TOKEN=a\nSLACK_BOT_TOKEN=b\nLINEAR_API_KEY=c\n",
		filepath.Join(root, ".workspace", "settings.json"): `{"company": "acme", "agterm_workspace": "acme", "slack": {"workspace": "acme"},
  "linear": {"workspace": "acme", "team": "ABC", "default_label": "autopilot",
    "statuses": {"todo": "a", "planning": "b", "implementing": "c", "qa": "d", "review": "e", "pr": "f", "blocked": "g", "done": "h", "canceled": "i"}}}`,
		filepath.Join(root, ".workspace", "projects", "abc.json"): `{"slack_channel": "abc", "linear_team": "ABC", "repos": [{"name": "abc-api", "default_branch": "main", "deploy": {"manual": "run make release"}}]}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first, err := socket.NewServer(filepath.Join(settings, socket.FileName), socket.NewMux())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := first.Close(); err != nil {
			t.Error(err)
		}
	})
	var errOut bytes.Buffer

	code := serve(t.Context(), []string{"--settings", settings, "--agterm-socket", "/tmp/ap-none.sock"}, &errOut)

	if code != exitAlreadyRunning {
		t.Fatalf("exit %d, want %d for already running: %s", code, exitAlreadyRunning, errOut.String())
	}
	if !strings.Contains(errOut.String(), "already running") {
		t.Errorf("stderr = %q, want it to say already running", errOut.String())
	}
	if _, err := os.Stat(filepath.Join(settings, repository.DBFileName)); !os.IsNotExist(err) {
		t.Errorf("the second serve must stop before it opens the store: %v", err)
	}
}
