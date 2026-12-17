package opencode_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/opencode"
)

const allowAllOverlay = `{"permissions":[{"action":"*","resource":"*","effect":"allow"}]}`

func TestStartLine_DefaultProfileRunsTheConfiguredAgentWithTheAllowAllOverlay(t *testing.T) {
	line := opencode.StartLine(opencode.DefaultProfile(), "/autopilot run ACM-7")

	require.Equal(t, `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='`+allowAllOverlay+`' autopilot opencode --prompt '/autopilot run ACM-7'`, line)
}

func TestStartLine_ControlRoomPromptStaysBare(t *testing.T) {
	line := opencode.StartLine(opencode.DefaultProfile(), "/autopilot")

	require.Equal(t, `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='`+allowAllOverlay+`' autopilot opencode --prompt /autopilot`, line)
}

func TestStartLine_CarriesTheAgentAndModelOfTheProfile(t *testing.T) {
	cases := map[string]struct {
		profile opencode.Profile
		want    string
	}{
		"openai": {
			profile: opencode.Profile{Agent: "main", Model: "openai/gpt-6.1-sol#high", Overlay: opencode.AllowAll},
			want:    `autopilot opencode --agent main --model 'openai/gpt-6.1-sol#high' --prompt '/autopilot run ACM-7'`,
		},
		"google": {
			profile: opencode.Profile{Agent: "main", Model: "google-ai-plan/gemini-3.5-flash-lite#low", Overlay: opencode.AllowAll},
			want:    `autopilot opencode --agent main --model 'google-ai-plan/gemini-3.5-flash-lite#low' --prompt '/autopilot run ACM-7'`,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			line := opencode.StartLine(c.profile, "/autopilot run ACM-7")

			require.Equal(t, `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='`+allowAllOverlay+`' `+c.want, line)
		})
	}
}

func TestResumeLine_OpensTheSessionWithTheOverlayAndNoPrompt(t *testing.T) {
	line := opencode.ResumeLine(opencode.DefaultProfile(), "ses_old")

	require.Equal(t, `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='`+allowAllOverlay+`' autopilot opencode --session ses_old`, line)
}

func TestResumeLine_NoOverlaySetsOnlyTheHarness(t *testing.T) {
	line := opencode.ResumeLine(opencode.Profile{}, "ses_old")

	require.Equal(t, `AUTOPILOT_HARNESS=opencode autopilot opencode --session ses_old`, line)
}

// TestLines_TheShellPassesEveryWordUnchanged runs each line with a fake autopilot that prints what it got.
func TestLines_TheShellPassesEveryWordUnchanged(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nprintf 'harness=%s\\n' \"$AUTOPILOT_HARNESS\"\nprintf 'overlay=%s\\n' \"$OPENCODE_CONFIG_CONTENT\"\nfor a in \"$@\"; do printf 'arg=%s\\n' \"$a\"; done\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "autopilot"), []byte(script), 0o755))
	profile := opencode.Profile{Agent: "it's", Model: "google-ai-plan/gemini-3.5-flash-lite#low", Overlay: opencode.AllowAll}
	line := opencode.StartLine(profile, "say 'hi' $HOME #now")
	shells := [][]string{{"sh", "-c", line}}
	if _, err := exec.LookPath("zsh"); err == nil {
		shells = append(shells, []string{"zsh", "-f", "-o", "extendedglob", "-c", line})
	}
	for _, shell := range shells {
		t.Run(shell[0], func(t *testing.T) {
			cmd := exec.Command(shell[0], shell[1:]...)
			cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			out, err := cmd.CombinedOutput()

			require.NoError(t, err, string(out))
			require.Equal(t, strings.Join([]string{
				"harness=opencode",
				"overlay=" + allowAllOverlay,
				"arg=opencode", "arg=--agent", "arg=it's",
				"arg=--model", "arg=google-ai-plan/gemini-3.5-flash-lite#low",
				"arg=--prompt", "arg=say 'hi' $HOME #now",
			}, "\n")+"\n", string(out))
		})
	}
}

func TestProviders_EachProviderGetsItsLines(t *testing.T) {
	providers, err := opencode.ReadProviders(repoTable)
	require.NoError(t, err)
	cases := map[string]struct {
		provider      string
		start, start0 string
		resume        string
	}{
		"no provider record": {
			start:  `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --prompt '/autopilot run ACM-7'`,
			start0: `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --prompt /autopilot`,
			resume: `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --session ses_old`,
		},
		"openai keeps the lines of today": {
			provider: opencode.ProviderOpenAI,
			start:    `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --prompt '/autopilot run ACM-7'`,
			start0:   `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --prompt /autopilot`,
			resume:   `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --session ses_old`,
		},
		"google": {
			provider: google,
			start:    `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --provider google-ai-plan --prompt '/autopilot run ACM-7'`,
			start0:   `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --provider google-ai-plan --prompt /autopilot`,
			resume:   `AUTOPILOT_HARNESS=opencode OPENCODE_CONFIG_CONTENT='` + allowAllOverlay + `' autopilot opencode --provider google-ai-plan --session ses_old`,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			profile, err := providers.Profile(c.provider)

			require.NoError(t, err)
			require.Equal(t, c.start, opencode.StartLine(profile, "/autopilot run ACM-7"))
			require.Equal(t, c.start0, opencode.StartLine(profile, "/autopilot"))
			require.Equal(t, c.resume, opencode.ResumeLine(profile, "ses_old"))
		})
	}
}

func TestProviders_UnknownProviderFails(t *testing.T) {
	providers, err := opencode.ReadProviders(repoTable)
	require.NoError(t, err)

	_, err = providers.Profile("anthropic")

	require.EqualError(t, err, `autopilot has no models for the OpenCode provider "anthropic": use google-ai-plan or openai`)
	require.Error(t, providers.Check("anthropic"))
	require.NoError(t, providers.Check(opencode.ProviderOpenAI))
	require.NoError(t, providers.Check(google))
}

func TestProviders_OpenAIKeepsTheOwnersConfig(t *testing.T) {
	providers, err := opencode.ReadProviders(repoTable)
	require.NoError(t, err)

	for _, provider := range []string{"", opencode.ProviderOpenAI} {
		profile, err := providers.Profile(provider)

		require.NoError(t, err)
		require.Equal(t, opencode.DefaultProfile(), profile, provider)
	}
	// no table at all: OpenAI still gets the lines of today
	profile, err := opencode.Providers(nil).Profile(opencode.ProviderOpenAI)
	require.NoError(t, err)
	require.Equal(t, opencode.DefaultProfile(), profile)
}
