package antigravity_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/antigravity"
)

func TestLine(t *testing.T) {
	cases := map[string]struct {
		data antigravity.LineData
		want string
	}{
		"new conversation": {
			data: antigravity.LineData{Ensure: "/repo/skills/antigravity/scripts/ensure-agy.sh", SessionFile: "/w/.autopilot-runs/ACM-7/run/agy-session", Model: "gemini-4-neon-high", Prompt: "/autopilot run ACM-7"},
			want: `AGY="$(sh /repo/skills/antigravity/scripts/ensure-agy.sh --require-login)" && AUTOPILOT_HARNESS=antigravity AGY_SESSION_FILE=/w/.autopilot-runs/ACM-7/run/agy-session "$AGY" --dangerously-skip-permissions --model gemini-4-neon-high -i '/autopilot run ACM-7'`,
		},
		"resumed conversation": {
			data: antigravity.LineData{Ensure: "/repo/ensure-agy.sh", SessionFile: "/w/run/agy-session", Model: "gemini-4-carbon-high", Prompt: "autopilot restarted ACM-7: continue the run", Conversation: "0a1f5f1f-62c5-4dbe-a66e-e27c3f1f9842"},
			want: `AGY="$(sh /repo/ensure-agy.sh --require-login)" && AUTOPILOT_HARNESS=antigravity AGY_SESSION_FILE=/w/run/agy-session "$AGY" --conversation 0a1f5f1f-62c5-4dbe-a66e-e27c3f1f9842 --dangerously-skip-permissions --model gemini-4-carbon-high -i 'autopilot restarted ACM-7: continue the run'`,
		},
		"folder trusted for the session": {
			data: antigravity.LineData{Ensure: "/repo/ensure-agy.sh", SessionFile: "/w/run/agy-session", Model: "gemini-4-neon-high", Prompt: "/autopilot run ACM-7", Trusted: []string{"/w/ACM-7", "/private/w/ACM-7"}},
			want: `AGY="$(sh /repo/ensure-agy.sh --require-login)" && AUTOPILOT_HARNESS=antigravity AGY_SESSION_FILE=/w/run/agy-session "$AGY" --settings '{"trustedWorkspaces":["/w/ACM-7","/private/w/ACM-7"]}' --dangerously-skip-permissions --model gemini-4-neon-high -i '/autopilot run ACM-7'`,
		},
		"paths with spaces and quotes": {
			data: antigravity.LineData{Ensure: "/my repo/ensure-agy.sh", SessionFile: "/it's/agy-session", Model: "gemini-4-neon-high", Prompt: "/autopilot run ACM-7"},
			want: `AGY="$(sh '/my repo/ensure-agy.sh' --require-login)" && AUTOPILOT_HARNESS=antigravity AGY_SESSION_FILE='/it'\''s/agy-session' "$AGY" --dangerously-skip-permissions --model gemini-4-neon-high -i '/autopilot run ACM-7'`,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := antigravity.Line(c.data)

			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}

func TestModel(t *testing.T) {
	cases := map[string]string{
		"":                                    "gemini-4-neon-high",
		"gemini-4-carbon-high":                "gemini-4-carbon-high",
		"google-ai-plan/gemini-4-neon#xhigh":  "gemini-4-neon-xhigh",
		"google-ai-plan/gemini-4-carbon#high": "gemini-4-carbon-high",
		"openai/gpt-5.5#high":                 "gemini-4-neon-high",
	}
	for model, want := range cases {
		t.Run(model, func(t *testing.T) {
			require.Equal(t, want, antigravity.Model(model))
		})
	}
}

func TestEnsureScript_EnvWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ensure-agy.sh")
	t.Setenv(antigravity.EnsureEnv, path)

	got, err := antigravity.EnsureScript()

	require.NoError(t, err)
	require.Equal(t, path, got)
}

func TestEnsureScript_NoRepoAboveTheProgramNamesTheEnv(t *testing.T) {
	// go test runs its binary from a temporary build folder, which no skills repository holds
	t.Setenv(antigravity.EnsureEnv, "")

	_, err := antigravity.EnsureScript()

	require.ErrorContains(t, err, antigravity.EnsureEnv)
}

func TestTrusted(t *testing.T) {
	physical := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(physical, link))
	real, err := filepath.EvalSymlinks(physical)
	require.NoError(t, err)

	require.Equal(t, []string{real}, antigravity.Trusted(real))
	require.Equal(t, []string{link, real}, antigravity.Trusted(link))
	require.Equal(t, []string{"/no/such/dir"}, antigravity.Trusted("/no/such/dir"))
}
