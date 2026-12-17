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
	providers, err := opencode.ReadProviders(repoTable)
	require.NoError(t, err)
	for _, provider := range []string{"", opencode.ProviderOpenAI, google} {
		profile, err := providers.Profile(provider)
		require.NoError(t, err)
		want := opencode.StartLine(profile, "/autopilot")

		t.Run("watch.sh "+provider, func(t *testing.T) {
			line, output, err := watchLine(t, provider)

			require.NoError(t, err, output)
			require.Equal(t, want, line)
		})

		t.Run("autopilot-start-workspaces "+provider, func(t *testing.T) {
			line, output, err := startWorkspacesLine(t, provider)

			require.NoError(t, err, output)
			require.Equal(t, want, line)
		})

		t.Run("box-session.sh "+provider, func(t *testing.T) {
			line, err := boxSessionLine(t, provider)

			require.NoError(t, err)
			require.Equal(t, want, line)
		})
	}
}

func TestControlRoomScripts_RefuseAnInvalidProvider(t *testing.T) {
	const invalid = "x'; touch pwned; '"

	// an empty record is a failed detection: it never starts the control room on the owner's config
	for _, record := range []string{invalid, emptyRecord} {
		t.Run("watch.sh "+record, func(t *testing.T) {
			line, output, err := watchLine(t, record)

			require.NoError(t, err, output)
			require.Contains(t, output, "the provider record is empty or invalid")
			require.Empty(t, line)
		})

		t.Run("autopilot-start-workspaces "+record, func(t *testing.T) {
			line, output, err := startWorkspacesLine(t, record)

			require.Error(t, err)
			require.Contains(t, output, "invalid autopilot provider: the record is empty or invalid")
			require.Empty(t, line)
		})
	}

	t.Run("box-session.sh", func(t *testing.T) {
		cmd := exec.Command("bash", filepath.Join(skillDir, "scripts", "box-session.sh"), "main", "acme", "token", "", "opencode", "", invalid)
		cmd.Env = append(os.Environ(), "HOME="+t.TempDir())

		output, err := cmd.CombinedOutput()

		require.Error(t, err)
		require.Contains(t, string(output), "box: invalid provider")
	})
}

func TestStartWorkspaces_OneBadRecordDoesNotStopTheOtherWorkspaces(t *testing.T) {
	home := t.TempDir()
	out := filepath.Join(home, "line")
	writeExecutable(t, filepath.Join(home, ".local", "bin", "agtermctl"), fakeAgtermctl)
	writeExecutable(t, filepath.Join(home, "bin", "mountpoint"), "#!/bin/sh\nexit 0\n")
	for ws, provider := range map[string]string{"acme": emptyRecord, "zeta": opencode.ProviderOpenAI} {
		settings := filepath.Join(home, "workspaces", ws, ".workspace", "autopilot")
		writeProvider(t, settings, provider)
		require.NoError(t, os.WriteFile(filepath.Join(settings, "config.yaml"), nil, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(settings, "harness"), []byte("opencode\n"), 0o600))
	}
	cmd := exec.Command("bash", filepath.Join(skillDir, "remote", "autopilot-start-workspaces"))
	cmd.Env = append(os.Environ(), "OUT="+out, "HOME="+home,
		"PATH="+filepath.Join(home, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))

	output, err := cmd.CombinedOutput()

	require.Error(t, err)
	require.Contains(t, string(output), "acme: invalid autopilot provider: the record is empty or invalid")
	require.Contains(t, string(output), "zeta: auto main started")
	require.NotContains(t, string(output), "no workspace needed a start")
	// the OpenAI start line, byte for byte the line of the service
	require.Equal(t, opencode.StartLine(opencode.DefaultProfile(), "/autopilot"), readLine(t, out))
}

// watchLine is the line that watch.sh starts for an OpenCode control room whose provider file holds provider.
func watchLine(t *testing.T, provider string) (string, string, error) {
	t.Helper()
	home := t.TempDir()
	out := filepath.Join(home, "line")
	// watch.sh sets its own PATH, which starts with $HOME/.local/bin
	writeExecutable(t, filepath.Join(home, ".local", "bin", "agtermctl"), fakeAgtermctl)
	dir := filepath.Join(home, "acme")
	writeProvider(t, filepath.Join(dir, ".workspace", "autopilot"), provider)
	script := `. "$1" source 2>/dev/null; tree='{}'; start_session "$2" acme opencode`
	cmd := exec.Command("bash", "-c", script, "bash", filepath.Join(skillDir, "scripts", "watch.sh"), dir)
	cmd.Env = append(os.Environ(), "OUT="+out, "HOME="+home, "AUTOPILOT_WATCH_ROOT="+home)
	output, err := cmd.CombinedOutput()
	return readLine(t, out), string(output), err
}

// startWorkspacesLine is the line that autopilot-start-workspaces starts for an OpenCode workspace whose provider
// file holds provider.
func startWorkspacesLine(t *testing.T, provider string) (string, string, error) {
	t.Helper()
	home := t.TempDir()
	out := filepath.Join(home, "line")
	writeExecutable(t, filepath.Join(home, ".local", "bin", "agtermctl"), fakeAgtermctl)
	writeExecutable(t, filepath.Join(home, "bin", "mountpoint"), "#!/bin/sh\nexit 0\n")
	settings := filepath.Join(home, "workspaces", "acme", ".workspace", "autopilot")
	writeProvider(t, settings, provider)
	require.NoError(t, os.WriteFile(filepath.Join(settings, "config.yaml"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(settings, "harness"), []byte("opencode\n"), 0o600))
	cmd := exec.Command("bash", filepath.Join(skillDir, "remote", "autopilot-start-workspaces"))
	cmd.Env = append(os.Environ(), "OUT="+out, "HOME="+home,
		"PATH="+filepath.Join(home, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	return readLine(t, out), string(output), err
}

// boxSessionLine is the control room line of box-session.sh for provider, from its helpers block.
func boxSessionLine(t *testing.T, provider string) (string, error) {
	t.Helper()
	script := `eval "$(sed -n '/^# --- OpenCode 2 helpers/,/^# --- end of the OpenCode 2 helpers/p' "$1")"; control_room_line "$2"`
	out, err := exec.Command("bash", "-c", script, "bash", filepath.Join(skillDir, "scripts", "box-session.sh"), provider).Output()
	return string(out), err
}

func TestControlRoomScripts_CarryRecordedModel(t *testing.T) {
	providers, err := opencode.ReadProviders(repoTable)
	require.NoError(t, err)
	const explicitModel = "google-ai-plan/gemini-4-hydrogen#high"
	profile, err := providers.Profile(google)
	require.NoError(t, err)
	profile.Model = explicitModel
	want := opencode.StartLine(profile, "/autopilot")

	t.Run("watch.sh", func(t *testing.T) {
		home := t.TempDir()
		out := filepath.Join(home, "line")
		writeExecutable(t, filepath.Join(home, ".local", "bin", "agtermctl"), fakeAgtermctl)
		dir := filepath.Join(home, "acme")
		settings := filepath.Join(dir, ".workspace", "autopilot")
		writeProvider(t, settings, google)
		require.NoError(t, os.WriteFile(filepath.Join(settings, "model"), []byte(explicitModel+"\n"), 0o600))
		script := `. "$1" source 2>/dev/null; tree='{}'; start_session "$2" acme opencode`
		cmd := exec.Command("bash", "-c", script, "bash", filepath.Join(skillDir, "scripts", "watch.sh"), dir)
		cmd.Env = append(os.Environ(), "OUT="+out, "HOME="+home, "AUTOPILOT_WATCH_ROOT="+home)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		require.Equal(t, want, readLine(t, out))
	})

	t.Run("autopilot-start-workspaces", func(t *testing.T) {
		home := t.TempDir()
		out := filepath.Join(home, "line")
		writeExecutable(t, filepath.Join(home, ".local", "bin", "agtermctl"), fakeAgtermctl)
		writeExecutable(t, filepath.Join(home, "bin", "mountpoint"), "#!/bin/sh\nexit 0\n")
		settings := filepath.Join(home, "workspaces", "acme", ".workspace", "autopilot")
		writeProvider(t, settings, google)
		require.NoError(t, os.WriteFile(filepath.Join(settings, "model"), []byte(explicitModel+"\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(settings, "config.yaml"), nil, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(settings, "harness"), []byte("opencode\n"), 0o600))
		cmd := exec.Command("bash", filepath.Join(skillDir, "remote", "autopilot-start-workspaces"))
		cmd.Env = append(os.Environ(), "OUT="+out, "HOME="+home,
			"PATH="+filepath.Join(home, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		require.Equal(t, want, readLine(t, out))
	})

	t.Run("box-session.sh", func(t *testing.T) {
		script := `eval "$(sed -n '/^# --- OpenCode 2 helpers/,/^# --- end of the OpenCode 2 helpers/p' "$1")"; control_room_line "$2" "$3"`
		out, err := exec.Command("bash", "-c", script, "bash", filepath.Join(skillDir, "scripts", "box-session.sh"), google, explicitModel).Output()
		require.NoError(t, err)
		require.Equal(t, want, string(out))
	})
}

// emptyRecord stands for a provider file with no content.
const emptyRecord = "(empty record)"

// writeProvider makes the settings folder and writes the provider file; an empty provider writes no file.
func writeProvider(t *testing.T, settings, provider string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(settings, 0o755))
	switch provider {
	case "":
	case emptyRecord:
		require.NoError(t, os.WriteFile(filepath.Join(settings, "provider"), nil, 0o600))
	default:
		require.NoError(t, os.WriteFile(filepath.Join(settings, "provider"), []byte(provider+"\n"), 0o600))
	}
}

func readLine(t *testing.T, path string) string {
	t.Helper()
	line, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return string(line)
}
