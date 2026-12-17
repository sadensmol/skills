package cli

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeSessions(t *testing.T) {
	cases := map[string]struct {
		env    map[string]string
		native string
		claude string
	}{
		"Claude Code":                          {env: map[string]string{"CLAUDE_CODE_SESSION_ID": "sess-1"}, native: "sess-1", claude: "sess-1"},
		"agy":                                  {env: map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "conv-1"}, native: "conv-1"},
		"agy started from a Claude Code shell": {env: map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "conv-1", "CLAUDE_CODE_SESSION_ID": "sess-1"}, native: "conv-1"},
		"OpenCode":                             {},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			env := Env{Getenv: func(key string) string { return c.env[key] }}

			require.Equal(t, c.native, nativeSession(env))
			require.Equal(t, c.claude, claudeSession(env))
		})
	}
}
