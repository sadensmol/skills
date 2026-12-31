package tests

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/agterm"
)

// recordedScreen is the text of an OpenCode 2.5.1 pane recorded in testdata/opencode-v2/screens.
func recordedScreen(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", "opencode-v2", "screens", name))
	require.NoError(t, err)
	return string(body)
}

func TestOpenCodeScreen_RecordedStates(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]struct {
		draft  string
		idle   bool
		tokens int
	}{
		"idle.txt":                          {idle: true, tokens: 28100},
		"busy.txt":                          {},
		"draft.txt":                         {draft: "draft line not sent", tokens: 28100},
		"slash-popup.txt":                   {draft: "/compact", tokens: 28100},
		"compact-queued.txt":                {tokens: 28100},
		"compact-in-progress.txt":           {tokens: 28500},
		"compact-done.txt":                  {idle: true},
		"openai-idle-no-prompt.txt":         {idle: true},
		"standalone-typed-prompt-done.txt":  {idle: true, tokens: 27000},
		"agent-not-found-cold-location.txt": {idle: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			screen := recordedScreen(t, name)

			tokens, openCode := agterm.OpenCodeTokens(screen)

			assert.Equal(t, want.draft, agterm.Draft(screen))
			assert.Equal(t, want.idle, agterm.Idle(screen))
			assert.True(t, openCode)
			assert.Equal(t, want.tokens, tokens)
		})
	}
}

const (
	openCodeOpenAIUsageError    = "     Error: The usage limit has been reached"
	openCodeGoogleMonthlyError  = "     Error: You've reached your monthly Google AI\n     Ultra allowance in third-party apps. Switch to a Gemini API key or wait for it to reset."
	openCodeRecordedReply       = "     + 1 thought"
	openCodeRecordedUserMessage = "  ┃\n  ┃  Reply with"
)

// fails when an idle OpenCode session stopped on a plan limit is not told apart, or an older or drafted-over error is.
func TestQuotaExhausted_OpenCodeScreens(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		screen string
		file   string
		limit  agterm.QuotaLimit
	}{
		"openai usage limit in the last turn":    {file: "idle.txt", screen: openCodeOpenAIUsageError, limit: agterm.QuotaOpenAIUsage},
		"google monthly allowance in last turn":  {file: "idle.txt", screen: openCodeGoogleMonthlyError, limit: agterm.QuotaGoogleMonthly},
		"limit error under a draft":              {file: "draft.txt", screen: openCodeOpenAIUsageError},
		"turn with no error":                     {file: "idle.txt", screen: openCodeRecordedReply},
		"limit text quoted by the reply":         {file: "idle.txt", screen: "     The usage limit has been reached, the log says"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			screen := strings.Replace(recordedScreen(t, c.file), openCodeRecordedReply, c.screen, 1)

			limit, exhausted := agterm.QuotaExhausted(screen)

			assert.Equal(t, c.limit, limit)
			assert.Equal(t, c.limit != "", exhausted)
		})
	}
	t.Run("limit error of an earlier turn", func(t *testing.T) {
		t.Parallel()
		screen := strings.Replace(recordedScreen(t, "idle.txt"), openCodeRecordedUserMessage,
			fmt.Sprintf("%s\n\n%s", openCodeOpenAIUsageError, openCodeRecordedUserMessage), 1)

		_, exhausted := agterm.QuotaExhausted(screen)

		assert.False(t, exhausted)
	})
}

var openCodeDeviceScreen = fmt.Sprintf("%s%s    ctrl+p commands", `  ┃  compatible; do not stop the owner's test.; continue the run
  ┃

  ┃
  ┃
  ┃
  ┃  Main auto · GPT-6.1 Sol OpenAI · high                                                          131.7K (13%)  wk 82% ↻Thu 15:04  reset 8d ago      /work/acme/.
  ┃                                                                                                                              build-host-local      autopilot-runs/ACM-5
  ┃                                                                                                               cpu 12% gpu 0% mem 53% disk 54%
  ╹`, strings.Repeat("▀", 144))

func TestOpenCodeScreen_DeviceFooterPreservesTheInput(t *testing.T) {
	t.Parallel()
	for _, draft := range []string{"", "stop after the gate", "cpu 99%", "Main auto · my draft\n  ┃  keep this line too", "Main auto · my draft\n  ┃  build-host-local\n  ┃  cpu 99%"} {
		t.Run(fmt.Sprintf("draft %q", draft), func(t *testing.T) {
			t.Parallel()
			screen := strings.Replace(openCodeDeviceScreen, "\n  ┃\n  ┃\n  ┃\n", fmt.Sprintf("\n  ┃\n  ┃  %s\n  ┃\n", draft), 1)
			want := strings.ReplaceAll(draft, "\n  ┃  ", "\n")

			assert.Equal(t, want, agterm.Draft(screen))
			assert.Equal(t, draft == "", agterm.Idle(screen))
		})
	}
}

func TestOpenCodeScreen_UnknownFooterTextIsNotDiscarded(t *testing.T) {
	t.Parallel()
	for _, screen := range []string{
		strings.Replace(openCodeDeviceScreen, "build-host-local", "please keep this draft", 1),
		strings.Replace(openCodeDeviceScreen, "cpu 12% gpu 0% mem 53% disk 54%", "cpu 12% please keep this draft", 1),
		strings.Replace(openCodeDeviceScreen, "Main auto · GPT-6.1 Sol OpenAI · high", "please keep this draft", 1),
	} {
		assert.NotEmpty(t, agterm.Draft(screen))
		assert.False(t, agterm.Idle(screen))
	}
}

const compactOpenCodeFooter = "Mainauto ·Atlas-3 ExampleA · medium 64.5K (9%)    wk37% reset4hago\nI                          cpu7% gpu3% mem41% disk29%"

func nativeFooterScreen(draft, footer string) string {
	return fmt.Sprintf("  ┃  %s\n  ┃\n  ┃  %s\n  ╹%s", strings.ReplaceAll(draft, "\n", "\n  ┃  "), strings.ReplaceAll(footer, "\n", "\n  ┃  "), strings.Repeat("▀", 100))
}

func TestOpenCodeScreen_NativeFooterLayoutsPreserveTheInput(t *testing.T) {
	t.Parallel()
	for name, footer := range map[string]string{
		"compact two rows": compactOpenCodeFooter,
		"spaced two rows": "Main auto · Atlas-3 ExampleAI · medium\ncpu 7% gpu 3% mem 41% disk 29%",
		"three rows": "Main auto · Atlas-3 ExampleAI · medium\nbuild-node\ncpu 7% gpu 3% mem 41% disk 29%",
		"no device": "Main auto · Atlas-3 ExampleAI · medium",
		"wrapped provider": "Main auto · Atlas-3\nExampleAI · medium\ncpu7% mem41%",
		"wrapped metrics": "Main auto · Atlas-3 ExampleAI · medium\ncpu7% gpu3%\nmem41% disk29%",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, draft := range []string{"", "keep my draft\nand this line", "Ask anything", "Ask anything about this\nkeep this line too", "Main auto · Atlas-3 ExampleAI · medium\nbuild-node\ncpu 7% gpu 3% mem 41% disk 29%"} {
				screen := nativeFooterScreen(draft, footer)
				assert.Equal(t, draft, agterm.Draft(screen))
				assert.Equal(t, draft == "", agterm.Idle(screen))
			}
		})
	}
}

func TestIdle_UnsafeNativeScreensStayBlocked(t *testing.T) {
	t.Parallel()
	for _, screen := range []string{
		"starting",
		fmt.Sprintf("  ┃\n  ┃  Main auto · Atlas-3 ExampleAI · medium\n  ╹%s", strings.Repeat("▀", 100)),
		"  ┃\n  ┃\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀",
		nativeFooterScreen("", "keep this unknown footer"),
		nativeFooterScreen("", "Main auto · Atlas-3\nplease keep this text\ncpu7% mem41%"),
		"─────────\n❯ ",
		fmt.Sprintf("%s\n%s", nativeFooterScreen("", compactOpenCodeFooter), commandDialog),
		fmt.Sprintf("%s\n%s", screenWithInput(""), bypassDialog),
		fmt.Sprintf("%s\n%s", screenWithInput(""), trustDialog),
	} {
		assert.False(t, agterm.Idle(screen), screen)
	}
	for _, marker := range []string{"esc to interrupt", "esc interrupt", "Esc to interrupt", "ESC INTERRUPT", "Esc to cancel", "enter to confirm"} {
		for _, screen := range []string{nativeFooterScreen("", compactOpenCodeFooter), screenWithInput("")} {
			assert.False(t, agterm.Idle(fmt.Sprintf("%s\n%s", screen, marker)), marker)
		}
	}
}

func TestClaudeScreen_DraftsAndIdle(t *testing.T) {
	t.Parallel()
	for _, draft := range []string{"", "stop after the gate", "cpu 99%", "Try \"keeping my draft\"", "Try \"keeping my draft\"\nand this line"} {
		t.Run(fmt.Sprintf("draft %q", draft), func(t *testing.T) {
			t.Parallel()
			screen := fmt.Sprintf("bypass permissions on\n%s", screenWithInput(draft))

			assert.Equal(t, draft, agterm.Draft(screen))
			assert.Equal(t, draft == "", agterm.Idle(screen))
			assert.True(t, agterm.Ready(screen))
		})
	}
}

func TestIdle_OnlyTheOpenCodeQueuedCompactionRuleBlocksTheBox(t *testing.T) {
	t.Parallel()
	claude := fmt.Sprintf("The control room waits while a compaction queued on OpenCode starts.\n%s", screenWithInput(""))
	openCode := strings.Replace(recordedScreen(t, "idle.txt"), "┃\n", "┃\nThe control room waits while a compaction queued on OpenCode starts.\n", 1)

	assert.True(t, agterm.Idle(claude))
	assert.True(t, agterm.Idle(openCode))
	assert.False(t, agterm.Idle(recordedScreen(t, "compact-queued.txt")))
}

func TestIdle_AScreenWithoutAnInputBoxIsNotIdle(t *testing.T) {
	assert.False(t, agterm.Idle("starting"))
}

func TestOpenCodeTokens(t *testing.T) {
	idle := recordedScreen(t, "idle.txt")
	for usage, want := range map[string]int{
		"105 (0%)":   105,
		"45.2K (23%)": 45200,
		"1.5M (75%)":  1500000,
		"         ":  0,
	} {
		got, ok := agterm.OpenCodeTokens(strings.Replace(idle, "28.1K (3%)", usage, 1))
		assert.True(t, ok)
		assert.Equal(t, want, got, usage)
	}
	_, ok := agterm.OpenCodeTokens("─────\n❯ \n─────\n  main · 20% (3%)")
	assert.False(t, ok)
}
