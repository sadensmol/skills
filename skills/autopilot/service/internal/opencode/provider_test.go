package opencode_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/opencode"
)

// fakeAuthList is an `opencode` whose `auth list --format json` prints $FAKE_LOGINS.
const fakeAuthList = `#!/bin/sh
[ "$*" = "auth list --format json" ] || exit 9
printf '%s' "$FAKE_LOGINS"
`

func TestSignedIn_NeedsAConnectionOfTheProvider(t *testing.T) {
	cases := map[string]struct {
		logins  string
		wantErr string
	}{
		"signed in":           {logins: `[{"id":"openai","name":"OpenAI","connections":[{}]},{"id":"google-ai-plan","name":"Google","connections":[{}]}]`},
		"no connection":       {logins: `[{"id":"google-ai-plan","name":"Google","connections":[]}]`, wantErr: "OpenCode is not signed in to google-ai-plan here: run `opencode auth login google-ai-plan`"},
		"only another":        {logins: `[{"id":"openai","name":"OpenAI","connections":[{}]}]`, wantErr: "not signed in to google-ai-plan"},
		"unreadable sign-ins": {logins: `not json`, wantErr: "cannot read the OpenCode sign-ins"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "opencode"), []byte(fakeAuthList), 0o755))
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FAKE_LOGINS", c.logins)

			err := opencode.SignedIn(t.Context(), google)

			if c.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, c.wantErr)
		})
	}
}
