package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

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
