package tests

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sadensmol/autopilot/internal/agterm"
)

// openCodeScreen is an OpenCode 1.19 screen with this text in its input box and this footer.
func openCodeScreen(draft, footer string) string {
	return strings.Join([]string{
		"  ┃",
		"  ┃  an earlier message                          Context",
		"  ┃",
		"",
		"     a reply",
		"",
		"  ┃",
		"  ┃  " + draft,
		"  ┃                                              /work/acme",
		"  ┃  Build auto · m mock                         acme",
		"  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀",
		"   " + footer,
	}, "\n")
}

func TestOpenCodeScreen_EmptyInputIsIdle(t *testing.T) {
	screen := openCodeScreen("", "/work/acme    105 (0%)  ctrl+p commands    • OpenCode 1.19.6")

	assert.Empty(t, agterm.Draft(screen))
	assert.True(t, agterm.Idle(screen))
}

func TestOpenCodeScreen_TheOwnersDraftIsFound(t *testing.T) {
	screen := openCodeScreen("my draft text", "/work/acme    105 (0%)")

	assert.Equal(t, "my draft text", agterm.Draft(screen))
	assert.False(t, agterm.Idle(screen))
}

func TestOpenCodeScreen_ARunningTurnIsNotIdle(t *testing.T) {
	assert.False(t, agterm.Idle(openCodeScreen("", "⬝⬝■■■  esc interrupt    105 (0%)")))
}

var openCodeDeviceScreen = fmt.Sprintf("%s%s    • OpenCode 1.19.6", `  ┃  compatible; do not stop the owner's test.; continue the run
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

func TestClaudeScreen_DraftsAndIdle(t *testing.T) {
	t.Parallel()
	for _, draft := range []string{"", "stop after the gate", "cpu 99%"} {
		t.Run(fmt.Sprintf("draft %q", draft), func(t *testing.T) {
			t.Parallel()
			screen := fmt.Sprintf("bypass permissions on\n%s", screenWithInput(draft))

			assert.Equal(t, draft, agterm.Draft(screen))
			assert.Equal(t, draft == "", agterm.Idle(screen))
			assert.True(t, agterm.Ready(screen))
		})
	}
}

func TestIdle_AScreenWithoutAnInputBoxIsNotIdle(t *testing.T) {
	assert.False(t, agterm.Idle("starting"))
}

func TestOpenCodeTokens(t *testing.T) {
	for footer, want := range map[string]int{
		"/work/acme    105 (0%)  ctrl+p":   105,
		"/work/acme    45.2K (23%)  ctrl+p": 45200,
		"/work/acme    1.5M (75%)  ctrl+p":  1500000,
		"/work/acme    ctrl+p":              0,
	} {
		got, ok := agterm.OpenCodeTokens(openCodeScreen("", footer))
		assert.True(t, ok)
		assert.Equal(t, want, got, footer)
	}
	_, ok := agterm.OpenCodeTokens("─────\n❯ \n─────\n  main · 20% (3%)")
	assert.False(t, ok)
}
