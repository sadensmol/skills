package transcript_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/transcript"
)

const (
	bigTurn  = `{"type":"assistant","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":2000,"cache_read_input_tokens":150000,"output_tokens":5}}}`
	sideTurn = `{"type":"assistant","isSidechain":true,"message":{"usage":{"input_tokens":7}}}`
	compact  = `{"type":"system","subtype":"compact_boundary"}`
	newTurn  = `{"type":"assistant","message":{"usage":{"input_tokens":30000}}}`
)

func TestClaudeTokens(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  int
	}{
		"the newest turn of the main conversation": {lines: []string{newTurn, bigTurn, sideTurn, `{"type":"user"}`}, want: 152010},
		"nothing after a compaction":               {lines: []string{bigTurn, compact}},
		"the turn after a compaction":              {lines: []string{bigTurn, compact, newTurn}, want: 30000},
		"a line that is still written":             {lines: []string{newTurn, `{"type":"assist`}, want: 30000},
	} {
		t.Run(name, func(t *testing.T) {
			projects := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(projects, "p"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(projects, "p", "id-1.jsonl"), []byte(strings.Join(tc.lines, "\n")), 0o644))

			got, err := transcript.ClaudeTokens(projects, "id-1")

			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestClaudeTokens_NoTranscriptIsZero(t *testing.T) {
	for _, session := range []string{"", "gone"} {
		got, err := transcript.ClaudeTokens(t.TempDir(), session)
		require.NoError(t, err)
		require.Zero(t, got)
	}
}

// fakeOpenCode puts an `opencode` on PATH that prints the text.
func fakeOpenCode(t *testing.T, text string) {
	t.Helper()
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ncat <<'EOF'\n%sEOF\n", text)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0o755))
	t.Setenv("PATH", fmt.Sprintf("%s:%s", bin, os.Getenv("PATH")))
}

func TestOpenCodeSession_IsTheNewestOneOfTheFolder(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	fakeOpenCode(t, fmt.Sprintf(`[{"id":"ses_other","updated":99,"directory":"/elsewhere"},{"id":"ses_old","updated":1,"directory":%q},{"id":"ses_new","updated":2,"directory":%q}]
`, dir, dir))

	got, err := transcript.OpenCodeSession(t.Context(), link)

	require.NoError(t, err)
	require.Equal(t, "ses_new", got)
}

func TestOpenCodeSession_NoneIsEmpty(t *testing.T) {
	fakeOpenCode(t, "")

	got, err := transcript.OpenCodeSession(t.Context(), t.TempDir())

	require.NoError(t, err)
	require.Empty(t, got)
}
