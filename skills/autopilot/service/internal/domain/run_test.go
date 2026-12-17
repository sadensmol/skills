package domain_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
)

func TestRun_NativeHarness(t *testing.T) {
	cases := map[string]struct {
		run  domain.Run
		want string
	}{
		"recorded antigravity":                  {run: domain.Run{Harness: "antigravity", AgentSession: "conv-1"}, want: "antigravity"},
		"recorded opencode":                     {run: domain.Run{Harness: "opencode"}, want: "opencode"},
		"from before the record with a session": {run: domain.Run{AgentSession: "sess-1"}, want: "claude"},
		"from before the record without one":    {want: "opencode"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.want, c.run.NativeHarness())
		})
	}
}

func TestAntigravitySessionPath(t *testing.T) {
	require.Equal(t, "/w/.autopilot-runs/ACM-7/run/agy-session", domain.AntigravitySessionPath("/w/.autopilot-runs/ACM-7"))
}
