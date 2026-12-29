package git_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/git"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Kim Tester", "GIT_AUTHOR_EMAIL=kim@example.test",
		"GIT_COMMITTER_NAME=Kim Tester", "GIT_COMMITTER_EMAIL=kim@example.test",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// behindClone is a clone of a remote that gained one commit on notes.txt after the clone.
func behindClone(t *testing.T) (string, string) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin")
	clone := filepath.Join(root, "clone")
	runGit(t, root, "init", "--quiet", "--initial-branch=main", origin)
	require.NoError(t, os.WriteFile(filepath.Join(origin, "notes.txt"), []byte("one\n"), 0o644))
	runGit(t, origin, "add", "-A")
	runGit(t, origin, "commit", "--quiet", "-m", "one")
	runGit(t, root, "clone", "--quiet", origin, clone)
	require.NoError(t, os.WriteFile(filepath.Join(origin, "notes.txt"), []byte("two\n"), 0o644))
	runGit(t, origin, "commit", "--quiet", "-am", "two")
	return origin, clone
}

func TestPull(t *testing.T) {
	tests := map[string]struct {
		prepare     func(t *testing.T, clone string) string
		wantChanged bool
		wantNotes   string
	}{
		"a clean checkout behind its upstream fast-forwards": {
			prepare:     func(_ *testing.T, clone string) string { return clone },
			wantChanged: true,
			wantNotes:   "two\n",
		},
		"a local change on an incoming file is kept and nothing moves": {
			prepare: func(t *testing.T, clone string) string {
				require.NoError(t, os.WriteFile(filepath.Join(clone, "notes.txt"), []byte("mine\n"), 0o644))
				return clone
			},
			wantNotes: "mine\n",
		},
		"a worktree is never pulled": {
			prepare: func(t *testing.T, clone string) string {
				wt := filepath.Join(filepath.Dir(clone), "wt")
				runGit(t, clone, "worktree", "add", "--quiet", "-b", "side", wt)
				runGit(t, wt, "branch", "--quiet", "--set-upstream-to=origin/main")
				runGit(t, wt, "fetch", "--quiet")
				return wt
			},
			wantNotes: "one\n",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, clone := behindClone(t)
			dir := tc.prepare(t, clone)
			head := runGit(t, dir, "rev-parse", "HEAD")

			pulled, err := git.New().Pull(context.Background(), dir)

			require.NoError(t, err)
			require.Equal(t, tc.wantChanged, pulled.Changed, pulled.Result)
			notes, err := os.ReadFile(filepath.Join(dir, "notes.txt"))
			require.NoError(t, err)
			require.Equal(t, tc.wantNotes, string(notes))
			if !tc.wantChanged {
				require.Equal(t, head, runGit(t, dir, "rev-parse", "HEAD"))
			}
		})
	}
}
