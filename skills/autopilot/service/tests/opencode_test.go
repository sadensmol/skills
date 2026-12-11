package tests

import (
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
