package gh_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sadensmol/autopilot/internal/gh"
)

const testPRURL = "https://github.com/acme/acme-api/pull/12"

func writeFakeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}
	return path
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("marker file %s did not appear within 30s", path)
}

func TestClient_SubprocessErrors(t *testing.T) {
	// prevents exec.CommandContext timeouts and cancellations from reporting only signal: killed
	cases := map[string]struct {
		timeout     time.Duration
		script      func(ready string) string
		cancelEarly bool
		wantErr     error
		notWantErr  []error
		wantText    []string
		notWantText []string
	}{
		"client_timeout": {
			timeout:     2 * time.Second,
			script:      func(string) string { return "echo \"still running\" >&2\nexec sleep 10\n" },
			wantErr:     context.DeadlineExceeded,
			notWantErr:  []error{context.Canceled},
			wantText:    []string{"timed out after", "still running", "signal: killed"},
		},
		"parent_canceled": {
			timeout: 30 * time.Second,
			script: func(ready string) string {
				return "echo \"waiting\" >&2\n: > \"" + ready + "\"\nexec sleep 10\n"
			},
			cancelEarly: true,
			wantErr:     context.Canceled,
			notWantErr:  []error{context.DeadlineExceeded},
			wantText:    []string{"waiting", "signal: killed"},
			notWantText: []string{"timed out after"},
		},
		"external_signal_kill": {
			timeout:     5 * time.Second,
			script:      func(string) string { return "echo \"killed externally\" >&2\nkill -9 $$\nsleep 10\n" },
			notWantErr:  []error{context.DeadlineExceeded, context.Canceled},
			wantText:    []string{"killed externally", "signal: killed"},
			notWantText: []string{"timed out after"},
		},
		"non_zero_exit": {
			timeout:     5 * time.Second,
			script:      func(string) string { return "echo \"boom\" >&2\nexit 1\n" },
			notWantErr:  []error{context.DeadlineExceeded, context.Canceled},
			wantText:    []string{"boom", "exit status 1"},
			notWantText: []string{"timed out after"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ready := filepath.Join(t.TempDir(), "ready")
			bin := writeFakeScript(t, tc.script(ready))
			client := gh.New(bin, tc.timeout)

			ctx := context.Background()
			var cancel context.CancelFunc
			if tc.cancelEarly {
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
			}

			errCh := make(chan error, 1)
			go func() {
				_, callErr := client.View(ctx, testPRURL)
				errCh <- callErr
			}()
			if tc.cancelEarly {
				waitForFile(t, ready)
				cancel()
			}
			err := <-errCh

			if err == nil {
				t.Fatal("View returned no error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("error = %v, want errors.Is(%v)", err, tc.wantErr)
			}
			for _, unwanted := range tc.notWantErr {
				if errors.Is(err, unwanted) {
					t.Errorf("error = %v, must not wrap %v", err, unwanted)
				}
			}
			for _, part := range tc.wantText {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error = %q, want substring %q", err.Error(), part)
				}
			}
			for _, part := range tc.notWantText {
				if strings.Contains(err.Error(), part) {
					t.Errorf("error = %q, must not contain %q", err.Error(), part)
				}
			}
		})
	}
}
