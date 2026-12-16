package opencode_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/opencode"
)

// skillDir is the autopilot skill folder: this package is service/internal/opencode in it.
const skillDir = "../../.."

// fakeAgtermctl answers `tree` with no workspace, and for `session new` writes the command line that its
// `zsh -lc '…'` would run into $OUT.
const fakeAgtermctl = `#!/bin/sh
if [ "$1" = tree ]; then echo '{"result":{"tree":{"workspaces":[]}}}'; exit 0; fi
while [ $# -gt 0 ]; do [ "$1" = --command ] && { c="$2"; break; }; shift; done
zsh() { printf '%s' "$2" > "$OUT"; }
eval "$c"
`

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o755))
}

func TestControlRoomScripts_StartTheSameLineAsTheService(t *testing.T) {
	want := opencode.StartLine(opencode.DefaultProfile(), "/autopilot")

	t.Run("watch.sh", func(t *testing.T) {
		home := t.TempDir()
		out := filepath.Join(home, "line")
		// watch.sh sets its own PATH, which starts with $HOME/.local/bin
		writeExecutable(t, filepath.Join(home, ".local", "bin", "agtermctl"), fakeAgtermctl)
		script := `. "$1" source 2>/dev/null; tree='{}'; start_session /work/acme acme opencode`
		cmd := exec.Command("bash", "-c", script, "bash", filepath.Join(skillDir, "scripts", "watch.sh"))
		cmd.Env = append(os.Environ(), "OUT="+out, "HOME="+home, "AUTOPILOT_WATCH_ROOT="+home)

		output, err := cmd.CombinedOutput()

		require.NoError(t, err, string(output))
		line, err := os.ReadFile(out)
		require.NoError(t, err, string(output))
		require.Equal(t, want, string(line))
	})

	t.Run("autopilot-start-workspaces", func(t *testing.T) {
		home := t.TempDir()
		out := filepath.Join(home, "line")
		writeExecutable(t, filepath.Join(home, ".local", "bin", "agtermctl"), fakeAgtermctl)
		writeExecutable(t, filepath.Join(home, "bin", "mountpoint"), "#!/bin/sh\nexit 0\n")
		settings := filepath.Join(home, "workspaces", "acme", ".workspace", "autopilot")
		require.NoError(t, os.MkdirAll(settings, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(settings, "config.yaml"), nil, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(settings, "harness"), []byte("opencode\n"), 0o600))
		cmd := exec.Command("bash", filepath.Join(skillDir, "remote", "autopilot-start-workspaces"))
		cmd.Env = append(os.Environ(), "OUT="+out, "HOME="+home,
			"PATH="+filepath.Join(home, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))

		output, err := cmd.CombinedOutput()

		require.NoError(t, err, string(output))
		line, err := os.ReadFile(out)
		require.NoError(t, err, string(output))
		require.Equal(t, want, string(line))
	})

	t.Run("box-session.sh", func(t *testing.T) {
		script, err := os.ReadFile(filepath.Join(skillDir, "scripts", "box-session.sh"))
		require.NoError(t, err)
		require.Contains(t, want, " autopilot opencode --prompt /autopilot")
		require.Contains(t, string(script), "export AUTOPILOT_HARNESS=opencode \\\n      OPENCODE_CONFIG_CONTENT='"+opencode.AllowAll+"' \\\n")
		require.Contains(t, string(script), "exec zsh -lc 'autopilot opencode --prompt /autopilot'")
	})
}
