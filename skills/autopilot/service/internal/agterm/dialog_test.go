package agterm_test

import (
	"fmt"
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

// fails when custom statusline.py footer breaks agy idle/busy/draft detection or collides with Claude Code.
func TestAntigravityCustomStatusline(t *testing.T) {
	const (
		rule        = "────────────────────────────────────────────────────────────"
		fullFooter  = "Main · Gemini 4 Neon · 45% · high · 5h 0% left ↻ 23:29 · wk 48% left ↻ Thu 13:29 · cpu 7% gpu 0% mem 38% disk 82%"
		shortFooter = "Planning · Gemini 4 Neon · 12% · high"
		revFooter   = "Review · Gemini 4 Carbon · 30% · medium · 5h 90% left ↻ 11:02"
	)
	cases := map[string]struct {
		screen string
		agy    bool
		ready  bool
		draft  string
	}{
		"idle with full statusline footer": {
			screen: fmt.Sprintf("%s\n> ok\n\n  done\n\n%s\n>\n%s\n%s\n", rule, rule, rule, fullFooter),
			agy:    true,
			ready:  true,
		},
		"idle with short statusline footer": {
			screen: fmt.Sprintf("%s\n> ok\n\n  done\n%s\n>\n%s\n%s\n", rule, rule, rule, shortFooter),
			agy:    true,
			ready:  true,
		},
		"idle with review statusline footer": {
			screen: fmt.Sprintf("%s\n> ok\n\n  done\n%s\n>\n%s\n%s\n", rule, rule, rule, revFooter),
			agy:    true,
			ready:  true,
		},
		"busy Braille spinner above rule": {
			screen: fmt.Sprintf("⣾  Running command... 3s\n%s\n>\n%s\n%s\n", rule, rule, fullFooter),
			agy:    true,
		},
		"busy Braille spinner above Tip and blank line": {
			screen: fmt.Sprintf("⠋ Thinking... 4s\n  └ Tip: Use /compact to reduce context usage\n\n%s\n>\n%s\n%s\n", rule, rule, fullFooter),
			agy:    true,
		},
		"user draft with statusline footer": {
			screen: fmt.Sprintf("%s\n> g\n%s\n%s\n", rule, rule, fullFooter),
			agy:    true,
			draft:  "g",
		},
		"slash popup with statusline footer": {
			screen: fmt.Sprintf("%s\n> /\n%s\n> /agents\n%s\n", rule, rule, fullFooter),
			agy:    true,
			draft:  "/",
		},
		"blocked input marker with statusline footer": {
			screen: fmt.Sprintf("esc to cancel\n%s\n>\n%s\n%s\n", rule, rule, fullFooter),
			agy:    true,
		},
		"trust dialog with statusline footer": {
			screen: fmt.Sprintf("Do you trust the contents of this project?\n> Yes, I trust this folder\n%s\n>\n%s\n%s\n", rule, rule, fullFooter),
			agy:    true,
		},
		"claude statusline does not collide": {
			screen: fmt.Sprintf("%s\n❯ \n%s\n  bypass permissions on\nMain · Opus · 66%%\n", rule, rule),
		},
		"claude statusline with quoted angle bracket and bypass marker does not collide": {
			screen: fmt.Sprintf("%s\n> quoted\n%s\n❯ \n%s\n  bypass permissions on\nMain · Opus · 66%%\n", rule, rule, rule),
		},
		"claude statusline without bypass marker does not collide": {
			screen: fmt.Sprintf("%s\n❯ \n%s\nMain · Opus · 66%%\n", rule, rule),
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.agy, agterm.AntigravityScreen(c.screen))
			require.Equal(t, c.ready, agterm.AntigravityReady(c.screen))
			if c.agy {
				require.Equal(t, c.ready, agterm.Idle(c.screen))
				require.Equal(t, c.draft, agterm.Draft(c.screen))
			}
		})
	}
}

// fails when post-429 quota exhaustion detection misses last-turn errors or re-triggers on historical 429s.
func TestAntigravityQuotaExhausted(t *testing.T) {
	const (
		rule   = "────────────────────────────────────────────────────────────"
		footer = "Main · Gemini 4 Neon · 45% · high · 5h 0% left ↻ 23:29 · wk 48% left ↻ Thu 13:29"
		native = "? for shortcuts        auto · Gemini 4 Neon · high"
	)
	cases := map[string]struct {
		screen string
		want   bool
	}{
		"individual quota reached in last turn": {
			screen: fmt.Sprintf("%s\n> autopilot inbox wait\n\n  Error: Individual Quota Reached\n\n%s\n>\n%s\n%s\n", rule, rule, rule, footer),
			want:   true,
		},
		"model quota reached in last turn": {
			screen: fmt.Sprintf("%s\n> run step\n  Model quota reached, retry later\n%s\n>\n%s\n%s\n", rule, rule, rule, footer),
			want:   true,
		},
		"resource_exhausted in last turn": {
			screen: fmt.Sprintf("%s\n> run step\n  status: RESOURCE_EXHAUSTED\n%s\n>\n%s\n%s\n", rule, rule, rule, footer),
			want:   true,
		},
		"code 429 in last turn": {
			screen: fmt.Sprintf("%s\n> run step\n  API failed with Code 429\n%s\n>\n%s\n%s\n", rule, rule, rule, footer),
			want:   true,
		},
		"native footer with 429 in last turn": {
			screen: fmt.Sprintf("%s\n> run step\n  Error: individual quota reached\n%s\n>\n%s\n%s\n", rule, rule, rule, native),
			want:   true,
		},
		"historical 429 above later completed turn": {
			screen: fmt.Sprintf("%s\n> turn 1\n  Error: individual quota reached (code 429)\n%s\n> turn 2\n  finished cleanly\n%s\n>\n%s\n%s\n", rule, rule, rule, rule, footer),
		},
		"historical 429 separated only by user prompt": {
			screen: fmt.Sprintf("> turn 1\n  RESOURCE_EXHAUSTED\n> turn 2\n  ok\n%s\n>\n%s\n%s\n", rule, rule, footer),
		},
		"429 mentioned in user prompt with clean reply": {
			screen: fmt.Sprintf("%s\n> fix code 429 detection\n  done\n%s\n>\n%s\n%s\n", rule, rule, rule, footer),
		},
		"429 in last turn while user has draft": {
			screen: fmt.Sprintf("%s\n> run step\n  Error: individual quota reached\n%s\n> wait\n%s\n%s\n", rule, rule, rule, footer),
		},
		"429 in last turn while spinner is running": {
			screen: fmt.Sprintf("%s\n> run step\n  Error: individual quota reached\n⠋ Retrying... 2s\n%s\n>\n%s\n%s\n", rule, rule, rule, footer),
		},
		"normal idle turn": {
			screen: fmt.Sprintf("%s\n> ok\n  done\n%s\n>\n%s\n%s\n", rule, rule, rule, footer),
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.want, agterm.AntigravityQuotaExhausted(c.screen))
		})
	}
}
