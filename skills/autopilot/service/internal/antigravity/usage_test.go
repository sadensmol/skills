package antigravity_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/antigravity"
)

func writeFakeAgy(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy")
	script := fmt.Sprintf("#!/bin/sh\n%s\n", body)
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return path
}

func TestUsageAndAvailable(t *testing.T) {
	t5h := time.Date(2026, 12, 18, 11, 2, 51, 0, time.UTC)
	tWeekly := time.Date(2026, 12, 24, 9, 29, 22, 0, time.UTC)
	cases := map[string]struct {
		payload string
		family  string
		wantOK  bool
		wantAt  time.Time
	}{
		"available gemini quota": {
			payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.47,"reset_time":"2026-12-24T09:29:22Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.9,"reset_time":"2026-12-18T11:02:51Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","window":"weekly","remaining_fraction":0,"reset_time":"2026-12-24T16:47:03Z"}]}]}}}`,
			family:  "",
			wantOK:  true,
		},
		"5h exhausted with reset time": {
			payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.48,"reset_time":"2026-12-24T09:29:22Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-18T11:02:51Z"}]}]}}}`,
			family:  "gemini",
			wantAt:  t5h,
		},
		"weekly exhausted with reset time": {
			payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0,"reset_time":"2026-12-24T09:29:22Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.5,"reset_time":"2026-12-18T11:02:51Z"}]}]}}}`,
			family:  "gemini-4-neon-high",
			wantAt:  tWeekly,
		},
		"both exhausted picks earliest reset time": {
			payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0,"reset_time":"2026-12-24T09:29:22Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-18T11:02:51Z"}]}]}}}`,
			family:  "gemini",
			wantAt:  t5h,
		},
		"exhausted with empty reset time": {
			payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.48,"reset_time":"2026-12-24T09:29:22Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0}]}]}}}`,
			family:  "gemini",
		},
		"3p family exhausted for claude model": {
			payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":1}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-18T11:02:51Z"}]}]}}}`,
			family:  "claude-opus-5-5",
			wantAt:  t5h,
		},
		"3p family available while gemini exhausted": {
			payload: `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2026-12-18T11:02:51Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","window":"5h","remaining_fraction":1}]}]}}}`,
			family:  "gpt-5",
			wantOK:  true,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			bin := writeFakeAgy(t, fmt.Sprintf("printf '%%s' '%s'", c.payload))

			quota, err := antigravity.Usage(t.Context(), bin)

			require.NoError(t, err)
			ok, resetAt := quota.Available(c.family)
			require.Equal(t, c.wantOK, ok)
			require.Equal(t, c.wantAt, resetAt)
		})
	}
}

func TestUsage_Errors(t *testing.T) {
	cases := map[string]string{
		"non-zero exit":     "echo 'auth required' >&2; exit 1",
		"invalid json":      "echo 'not json'",
		"no quota buckets":  `echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}'`,
		"bad reset_time":    `echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"not-a-time"}]}]}}}'`,
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			bin := writeFakeAgy(t, script)

			_, err := antigravity.Usage(t.Context(), bin)

			require.Error(t, err)
		})
	}
}
