package agterm_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/agterm"
)

// fakeTree makes an agtermctl that prints a tree whose session s-1 runs foreground.
func fakeTree(t *testing.T, foreground string) *agterm.Client {
	t.Helper()
	dir := t.TempDir()
	tree := fmt.Sprintf(`{"ok":true,"result":{"windows":[{"workspaces":[{"name":"acme","sessions":[{"id":"s-1","name":"x","realized":true%s}]}]}]}}`, foreground)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tree.json"), []byte(tree), 0o644))
	bin := filepath.Join(dir, "agtermctl")
	require.NoError(t, os.WriteFile(bin, []byte(fmt.Sprintf("#!/bin/sh\ncat %s\n", filepath.Join(dir, "tree.json"))), 0o755))
	return agterm.New(bin, "/tmp/ap-test.sock")
}

func TestHarness_Antigravity(t *testing.T) {
	cases := map[string]struct {
		foreground string
		env        map[string]string
		want       string
		err        string
	}{
		"agy in the foreground": {
			foreground: `,"foreground":["agy","--dangerously-skip-permissions","-i","/autopilot run ACM-7"]`,
			want:       "antigravity",
		},
		"agy by its path": {
			foreground: `,"foreground":["/opt/agy/bin/agy"]`,
			want:       "antigravity",
		},
		"caller session that names antigravity": {
			foreground: `,"foreground":["claude"]`,
			env:        map[string]string{"AUTOPILOT_CALLER_SESSION": "s-1", "AUTOPILOT_HARNESS": "antigravity"},
			want:       "antigravity",
		},
		"caller session inside agy": {
			env:  map[string]string{"AUTOPILOT_CALLER_SESSION": "s-1", "ANTIGRAVITY_AGENT": "1"},
			want: "antigravity",
		},
		"agy started from a Claude Code shell": {
			env:  map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "c-1", "CLAUDE_CODE_SESSION_ID": "c-2"},
			want: "antigravity",
		},
		"AUTOPILOT_HARNESS wins over the agy variables": {
			env:  map[string]string{"AUTOPILOT_HARNESS": "opencode", "ANTIGRAVITY_AGENT": "1"},
			want: "opencode",
		},
		"no harness anywhere": {
			want: "claude",
		},
		"unknown AUTOPILOT_HARNESS": {
			env: map[string]string{"AUTOPILOT_HARNESS": "gemini"},
			err: "AUTOPILOT_HARNESS must be claude, opencode or antigravity",
		},
		"unknown foreground program": {
			foreground: `,"foreground":["vim"]`,
			err:        "neither Claude Code, OpenCode nor Antigravity",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			for _, key := range []string{"AUTOPILOT_CALLER_SESSION", "AUTOPILOT_HARNESS", "ANTIGRAVITY_AGENT", "ANTIGRAVITY_CONVERSATION_ID", "CLAUDE_CODE_SESSION_ID"} {
				t.Setenv(key, c.env[key])
			}
			client := fakeTree(t, c.foreground)

			got, err := client.Harness(t.Context(), "s-1")

			if c.err != "" {
				require.ErrorContains(t, err, c.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}
