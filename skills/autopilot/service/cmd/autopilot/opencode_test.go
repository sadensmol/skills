package main

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	_ "modernc.org/sqlite"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/opencode"
)

func TestOpenCode_LaunchesInThePhysicalFolderWithThePrompt(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(real, link))
	t.Chdir(link)
	physical, err := filepath.EvalSymlinks(real)
	require.NoError(t, err)
	var gotDir string
	var serverEnv []string
	saved := openCodeLauncher
	t.Cleanup(func() { openCodeLauncher = saved })
	openCodeLauncher = func(dir string) opencode.Launcher {
		gotDir = dir
		return opencode.Launcher{
			StartServer: func(_ context.Context, env []string) (opencode.Server, error) {
				serverEnv = env
				return opencode.Server{}, io.EOF
			},
		}
	}

	code := openCode([]string{"--prompt", "/autopilot run ACM-7"}, io.Discard)

	require.Equal(t, exitError, code)
	require.Equal(t, physical, gotDir)
	require.True(t, slices.Contains(serverEnv, opencode.PromptEnv+"=/autopilot run ACM-7"))
}

// repoTable is the one per-role model table of the skills repository; absolute, since some tests change the folder.
var repoTable = func() string {
	path, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "..", "harness", "opencode", "provider-models.json"))
	if err != nil {
		panic(err)
	}
	return path
}()

func TestControlProvider_ReadsTheProviderFileOfTheControlRoom(t *testing.T) {
	t.Setenv(opencode.ProvidersEnv, repoTable)
	cases := map[string]struct {
		file    string
		want    string
		wantErr string
	}{
		"no file":    {},
		"empty file": {file: "\x00", wantErr: "is empty: start the control room from OpenCode again"},
		"blank file": {file: "\n", wantErr: "is empty: start the control room from OpenCode again"},
		"openai":     {file: "openai\n", want: "openai"},
		"google":     {file: "google-ai-plan\n", want: "google-ai-plan"},
		"unknown":    {file: "anthropic\n", wantErr: `no models for the OpenCode provider "anthropic"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			switch c.file {
			case "":
			case "\x00":
				require.NoError(t, os.WriteFile(filepath.Join(dir, "provider"), nil, 0o600))
			default:
				require.NoError(t, os.WriteFile(filepath.Join(dir, "provider"), []byte(c.file), 0o600))
			}

			got, err := controlProvider(dir)

			if c.wantErr != "" {
				require.ErrorContains(t, err, c.wantErr)
				require.ErrorContains(t, err, filepath.Join(dir, "provider"))
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}

func TestCheckConfig_RefusesAProviderWithoutModelsAndAnEmptyRecord(t *testing.T) {
	t.Setenv(opencode.ProvidersEnv, repoTable)
	for record, want := range map[string]string{
		"anthropic\n": `no models for the OpenCode provider "anthropic"`,
		"":            "is empty: start the control room from OpenCode again",
	} {
		t.Run(want, func(t *testing.T) {
			_, dir := newWorkspace(t, map[string]string{"abc": project("abc", "ABC", "")})
			require.NoError(t, os.WriteFile(filepath.Join(dir, "provider"), []byte(record), 0o600))
			var out, errOut bytes.Buffer

			code := checkConfig([]string{"--settings", dir}, &out, &errOut)

			require.Equal(t, exitError, code)
			require.Contains(t, errOut.String(), want)
		})
	}
}

func TestOpenCode_PassesTheProviderToTheLaunch(t *testing.T) {
	t.Chdir(t.TempDir())
	var signedIn []string
	saved := openCodeLauncher
	t.Cleanup(func() { openCodeLauncher = saved })
	openCodeLauncher = func(string) opencode.Launcher {
		return opencode.Launcher{
			SignedIn: func(_ context.Context, provider string) error {
				signedIn = append(signedIn, provider)
				return io.EOF
			},
			Providers: func() (opencode.Providers, error) { return opencode.ReadProviders(repoTable) },
		}
	}

	code := openCode([]string{"--provider", "google-ai-plan", "--prompt", "/autopilot"}, io.Discard)

	require.Equal(t, exitError, code)
	require.Equal(t, []string{"google-ai-plan"}, signedIn)
}

func TestControlModel_PrefersLiveControlSessionThenModelFile(t *testing.T) {
	t.Setenv(opencode.ProvidersEnv, repoTable)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "provider"), []byte("openai\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "model"), []byte("openai/gpt-6.1-sol#high\n"), 0o600))

	gotModel, err := controlModel(dir)
	require.NoError(t, err)
	require.Equal(t, "openai/gpt-6.1-sol#high", gotModel)

	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.Exec(`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT); INSERT INTO session_v2 (id, model) VALUES ('ses_main', '{"providerID":"google-ai-plan","id":"gemini-4-hydrogen","variant":"high"}');`)
	require.NoError(t, err)
	savedDB := openCodeDBPath
	t.Cleanup(func() { openCodeDBPath = savedDB })
	openCodeDBPath = func() (string, error) { return dbPath, nil }
	require.NoError(t, os.WriteFile(filepath.Join(dir, "control-session"), []byte("ses_main\n"), 0o600))

	gotProvider, err := controlProvider(dir)
	require.NoError(t, err)
	require.Equal(t, "google-ai-plan", gotProvider)
	gotModel, err = controlModel(dir)
	require.NoError(t, err)
	require.Equal(t, "google-ai-plan/gemini-4-hydrogen#high", gotModel)
}

func TestGoogleHarness(t *testing.T) {
	cases := map[string]struct {
		record  string
		missing bool
		want    string
		err     string
	}{
		"no record":       {missing: true, want: "antigravity"},
		"antigravity":     {record: "antigravity\n", want: "antigravity"},
		"opencode pinned": {record: "opencode\n", want: "opencode"},
		"unknown harness": {record: "claude\n", err: `holds "claude"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if !c.missing {
				require.NoError(t, os.WriteFile(filepath.Join(dir, googleHarnessFile), []byte(c.record), 0o644))
			}

			got, err := googleHarness(dir)

			if c.err != "" {
				require.ErrorContains(t, err, c.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}
