package agterm_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/agterm"
)

// the agy screens are the text of real agy 1.5 panes, read with `agtermctl session text`
func agyScreen(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return string(data)
}

func TestAntigravityScreens(t *testing.T) {
	cases := map[string]struct {
		file  string
		ready bool
		draft string
	}{
		"empty box after a turn":                   {file: "agy-ready.txt", ready: true},
		"empty box that shows the mode hint":       {file: "agy-ready-hint.txt", ready: true},
		"empty box over a running background task": {file: "agy-ready-task.txt", ready: true},
		"turn that runs a command":                 {file: "agy-busy.txt"},
		"typed draft":                              {file: "agy-draft.txt", draft: "Run the shell command: sleep 8; echo done. Then reply finished."},
		"slash command popup":                      {file: "agy-popup.txt", draft: "/"},
		"folder trust dialog":                      {file: "agy-trust.txt"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			screen := agyScreen(t, c.file)

			require.Equal(t, c.ready, agterm.AntigravityReady(screen))
			require.Equal(t, c.ready, agterm.Idle(screen))
			require.Equal(t, c.draft, agterm.Draft(screen))
			require.False(t, agterm.Ready(screen), "never the Claude Code prompt")
			_, openCode := agterm.OpenCodeTokens(screen)
			require.False(t, openCode)
		})
	}
}

func TestDialogAnswer_AntigravityTrustIsAcceptedWithEnter(t *testing.T) {
	dialog, keys, ok := agterm.DialogAnswer(agyScreen(t, "agy-trust.txt"))

	require.True(t, ok)
	require.Equal(t, agterm.DialogAntigravityTrust, dialog)
	require.Equal(t, []string{"\r"}, keys)
}

func TestDialogAnswer_AntigravityTrustWithNoSelectedIsNotAnswered(t *testing.T) {
	screen := "Do you trust the contents of this project?\n  Yes, I trust this folder\n> No, exit\n"

	_, _, ok := agterm.DialogAnswer(screen)

	require.False(t, ok)
}

func TestAntigravityReady_OtherHarnessScreens(t *testing.T) {
	cases := map[string]string{
		"claude prompt": "────────\n❯ \n────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n",
		"plain shell":   "$ ls\nfile.txt\n$ ",
		"empty":         "",
	}
	for name, screen := range cases {
		t.Run(name, func(t *testing.T) {
			require.False(t, agterm.AntigravityReady(screen))
		})
	}
}
