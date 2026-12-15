package transcript_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/transcript"
	"github.com/sadensmol/autopilot/tests"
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

func TestActivity_OpenCodeTracksTheCurrentWorkersWithoutCountingHealthChurn(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`create table session(id text primary key, directory text, parent_id text, time_archived integer, time_created integer);
		create table part(id text primary key, session_id text, time_updated integer, data text);`)
	require.NoError(t, err)
	_, err = db.Exec(`insert into session values ('old', ?, null, null, 1), ('parent', ?, null, null, 2), ('builder', ?, 'parent', null, 3), ('other', '/elsewhere', null, null, 4)`, base, base, base)
	require.NoError(t, err)
	_, err = db.Exec(`insert into part values
		('old-running', 'old', 9000, '{"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"make test"}}}'),
		('work', 'builder', 2000, '{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"repo/source.go"},"output":"not selected"}}'),
		('wait', 'parent', 8000, '{"type":"tool","tool":"task","state":{"status":"running"}}'),
		('inbox', 'parent', 9000, '{"type":"tool","tool":"background_shell","state":{"status":"running","input":{"command":"autopilot inbox wait --run ACM-9"}}}'),
		('status', 'parent', 9000, '{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"run/status.json"}}}'),
		('skill', 'parent', 9000, '{"type":"tool","tool":"skill","state":{"status":"completed"}}'),
		('todo', 'parent', 9000, '{"type":"tool","tool":"todowrite","state":{"status":"completed"}}'),
		('report-read', 'parent', 9000, '{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"run/builder-1.md"}}}'),
		('log-write', 'parent', 9000, '{"type":"tool","tool":"write","state":{"status":"completed","input":{"filePath":"run/run-log.md"}}}'),
		('log-shell', 'parent', 9000, '{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"cat run/run-log.md"}}}'),
		('text', 'parent', 9000, '{"type":"text","text":"I received the health nudge"}'),
		('unrelated', 'other', 9000, '{"type":"tool","tool":"edit","state":{"status":"completed"}}')`)
	require.NoError(t, err)
	a := transcript.Activity{OpenCodeDB: dbPath}

	p, err := a.Progress(t.Context(), base, "")

	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(2000), p.At)
	require.False(t, p.Busy, "a stale worker wait is not active work")
	_, err = db.Exec(`update part set time_updated = 10000 where id = 'work'`)
	require.NoError(t, err)
	p, err = a.Progress(t.Context(), base, "")
	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(10000), p.At)
	_, err = db.Exec(`insert into part values ('proof', 'builder', 11000, '{"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"make test"}}}')`)
	require.NoError(t, err)
	p, err = a.Progress(t.Context(), base, "")
	require.NoError(t, err)
	require.True(t, p.Busy)
	_, err = db.Exec(`update part set time_updated = 12000, data = '{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"make test"}}}' where id = 'proof'`)
	require.NoError(t, err)
	p, err = a.Progress(t.Context(), base, "")
	require.NoError(t, err)
	require.False(t, p.Busy)
	require.Equal(t, time.UnixMilli(12000), p.At)
}

func TestActivity_ClaudeIgnoresInboxTrafficAndReportsShellMetadata(t *testing.T) {
	t.Parallel()
	projects := t.TempDir()
	dir := filepath.Join(projects, "project", "parent", "subagents")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	parent := `{"type":"assistant","timestamp":"2026-01-01T12:00:00Z","message":{"content":[{"type":"tool_use","id":"wait","name":"Bash","input":{"command":"autopilot inbox wait --run ACM-9"}},{"type":"tool_use","id":"status","name":"Read","input":{"file_path":"run/status.json"}},{"type":"text","text":"Health nudge received"}]}}`
	require.NoError(t, os.WriteFile(filepath.Join(projects, "project", "parent.jsonl"), []byte(parent), 0o644))
	child := `{"type":"assistant","timestamp":"2026-01-01T10:00:00Z","message":{"content":[{"type":"tool_use","id":"test","name":"Bash","input":{"command":"make test"}}]}}`
	path := filepath.Join(dir, "child.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(child), 0o644))
	a := transcript.Activity{ClaudeProjects: projects}

	p, err := a.Progress(t.Context(), t.TempDir(), "parent")

	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC), p.At)
	require.True(t, p.Busy)
	result := `{"type":"user","timestamp":"2026-01-01T11:00:00Z","message":{"content":[{"type":"tool_result","tool_use_id":"test","content":"not selected"}]}}`
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("%s\n%s\n", child, result)), 0o644))
	p, err = a.Progress(t.Context(), t.TempDir(), "parent")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), p.At)
	require.False(t, p.Busy)
}

func TestActivity_CancelledChecksReturnWithoutTranscriptOutput(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	projects := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(projects, "project"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projects, "project", "parent.jsonl"), []byte("{\"text\":\"private output\"}\n"), 0o644))
	_, err := (transcript.Activity{ClaudeProjects: projects}).Progress(ctx, t.TempDir(), "parent")
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "private output")
}

func TestNativeAuditsRequireIndependentCompletedRoleInvocations(t *testing.T) {
	for _, harness := range []string{"opencode", "claude"} {
		for _, change := range []string{"valid", "caller role", "same child", "wrong parent", "missing completion", "failed write", "changed content", "stale final", "changed report", "pending child", "mixed final"} {
			t.Run(fmt.Sprintf("%s/%s", harness, change), func(t *testing.T) {
				t.Parallel()
				base := t.TempDir()
				reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
				bodies := []string{`{"verdict":"equivalent","audit":"QA inspects exact assertions"}`, `{"verdict":"equivalent","audit":"Reviewer independently inspects expectations"}`}
				for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
				fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base: base, Reports: reports, Bodies: bodies, Harness: harness})
				if harness == "opencode" {
					query := ""
					switch change {
					case "caller role": query = `update part set data=json_set(data,'$.state.input.subagent_type','general') where id='call-1'`
					case "same child": query = `update part set data=json_set(data,'$.state.metadata.sessionId','child-0') where id='call-1'`
					case "wrong parent": query = `update session set parent_id='other' where id='child-1'`
					case "missing completion": query = `update part set data=json_set(data,'$.state.status','running') where id='call-1'`
					case "failed write": query = `update part set data=json_set(data,'$.state.status','error') where id='write-1'`
					case "changed content": query = `update part set data=json_set(data,'$.state.input.content','forged') where id='write-1'`
					case "stale final": query = `update part set data=json_set(data,'$.text','old verdict') where id='text-1'`
					case "pending child": query = `update message set data=json_set(data,'$.time.completed',null) where id='final-1'`
					case "mixed final": query = `insert into part values ('extra-text','final-1','child-1',4,'{"type":"text","text":"not equivalent"}')`
					}
					if query != "" { _, err := fx.DB.Exec(query); require.NoError(t, err) }
				} else {
					path := fx.Parent
					if change == "failed write" || change == "changed content" || change == "stale final" || change == "pending child" || change == "wrong parent" || change == "mixed final" { path = fx.Children[1] }
					body, err := os.ReadFile(path)
					require.NoError(t, err)
					text := string(body)
					switch change {
					case "caller role": text = strings.ReplaceAll(text, "autopilot-reviewer", "general")
					case "same child": text = strings.ReplaceAll(text, "child-1", "child-0")
					case "wrong parent": text = strings.ReplaceAll(text, `"sessionId":"coordinator"`, `"sessionId":"other"`)
					case "missing completion": text = strings.ReplaceAll(text, `"status":"completed"`, `"status":"async_launched"`)
					case "failed write": text = strings.ReplaceAll(text, `"tool_use_id":"report-write"`, `"tool_use_id":"report-write","is_error":true`)
					case "changed content": text = strings.ReplaceAll(text, "Reviewer independently inspects expectations", "forged report contents")
					case "stale final": text = strings.ReplaceAll(text, "fixture-audit equivalent", "old-audit verdict")
					case "pending child": text = strings.ReplaceAll(text, `"stop_reason":"end_turn"`, `"stop_reason":"tool_use"`)
					case "mixed final": text = strings.ReplaceAll(text, `"text":"fixture-audit`, `"text":"not equivalent fixture-audit`)
					}
					require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
				}
				if change == "changed report" { require.NoError(t, os.WriteFile(reports[1], []byte("forged report"), 0o600)) }
				audits, err := fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run: fx.Run, Reports: reports})
				if change != "valid" { require.Error(t, err); return }
				require.NoError(t, err)
				require.Len(t, audits, 2)
				require.NotEqual(t, audits[0].Child, audits[1].Child)
				require.Equal(t, "coordinator", audits[0].Coordinator)
			})
		}
	}
}

func TestNativeAuditsAllowAQuotedRequestBeforeTheUnquotedVerdict(t *testing.T) {
	for _, harness := range []string{"opencode", "claude", "claude-background"} {
		for name, tc := range map[string]struct {
			prefix string
			allowed bool
		}{
			"quoted request": {prefix: `> Review the unchanged assertions.\n\n`, allowed: true},
			"quoted verdict only": {prefix: "> "},
			"conflicting text": {prefix: `> Review the unchanged assertions.\n\nNot equivalent.\n`},
		} {
			t.Run(fmt.Sprintf("%s/%s", harness, name), func(t *testing.T) {
				t.Parallel()
				base := t.TempDir()
				reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
				bodies := []string{"QA audit", "Reviewer audit"}
				for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
				fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base: base, Reports: reports, Bodies: bodies, Harness: harness})
				if harness == "opencode" {
					_, err := fx.DB.Exec(`update part set data=replace(data,'fixture-audit equivalent',?)`, fmt.Sprintf("%sfixture-audit equivalent", tc.prefix))
					require.NoError(t, err)
				} else {
					for _, path := range append([]string{fx.Parent}, fx.Children...) {
						body, err := os.ReadFile(path)
						require.NoError(t, err)
						body = []byte(strings.ReplaceAll(string(body), "fixture-audit equivalent", fmt.Sprintf("%sfixture-audit equivalent", tc.prefix)))
						require.NoError(t, os.WriteFile(path, body, 0o600))
					}
				}
				audits, err := fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run: fx.Run, Reports: reports})
				if !tc.allowed { require.Error(t, err); return }
				require.NoError(t, err)
				require.Len(t, audits, 2)
			})
		}
	}
}

func TestNativeOpenCodeAuditsRejectStaleInvocationTimingAndAncestry(t *testing.T) {
	for _, change := range []string{"late write", "old completion", "different child agent", "ambiguous coordinator", "missing original launch", "completed instant write"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
			bodies := []string{"QA audit", "Reviewer audit"}
			for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:reports, Bodies:bodies, Harness:"opencode"})
			query := ""
			switch change {
			case "late write": query = `update part set data=json_set(data,'$.state.time.end',35) where id='write-1'`
			case "old completion": query = `update part set data=json_set(data,'$.state.time.end',28) where id='call-1'`
			case "different child agent": query = `update session set agent='general' where id='child-1'`
			case "ambiguous coordinator": _, err := fx.DB.Exec(`insert into session values ('other', ?, null, 'main', null, 5)`, base); require.NoError(t, err)
			case "missing original launch": query = `update part set data=json_set(data,'$.state.input.task_id','child-1') where id='call-1'`
			case "completed instant write": query = `update part set data=json_set(data,'$.state.time.start',25) where id='write-1'`
			}
			if query != "" { _, err := fx.DB.Exec(query); require.NoError(t, err) }
			_, err := fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run:fx.Run, Reports:reports})
			if change == "completed instant write" { require.NoError(t, err) } else { require.Error(t, err) }
		})
	}
}

func TestNativeOpenCodeAuditsAcceptOnlyASingleReportAddPatch(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(fmt.Sprintf("extra-file-%t", extra), func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
			bodies := []string{"QA audit\n", "Reviewer audit\n"}
			for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:reports, Bodies:bodies, Harness:"opencode"})
			patch := fmt.Sprintf("*** Begin Patch\n*** Add File: %s\n+Reviewer audit\n", reports[1])
			if extra { patch = fmt.Sprintf("%s*** Add File: other.json\n+unrelated\n", patch) }
			patch = fmt.Sprintf("%s*** End Patch", patch)
			_, err := fx.DB.Exec(`update part set data=json_set(data,'$.tool','apply_patch','$.state.input',json_object('patchText',?)) where id='write-1'`, patch)
			require.NoError(t, err)
			_, err = fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run:fx.Run, Reports:reports})
			if extra { require.Error(t, err) } else { require.NoError(t, err) }
		})
	}
}

func TestNativeClaudeBackgroundAuditsRequireStampedCompletionNotices(t *testing.T) {
	for _, change := range []string{"valid", "copied text", "missing producer", "failed status", "wrong task", "wrong invocation", "wrong hash", "interim completion", "launch only", "retyped resume"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
			bodies := []string{"QA audit", "Reviewer audit"}
			for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:reports, Bodies:bodies, Harness:"claude-background"})
			body, err := os.ReadFile(fx.Parent)
			require.NoError(t, err)
			text := string(body)
			switch change {
			case "copied text": text = strings.ReplaceAll(text, `"kind":"task-notification"`, `"kind":"human"`)
			case "missing producer": text = strings.ReplaceAll(text, `"producer":"session-task"`, `"producer":"unknown"`)
			case "failed status": text = strings.ReplaceAll(text, "completed&lt;", "failed&lt;"); text = strings.ReplaceAll(text, "completed\\u003c", "failed\\u003c")
			case "wrong task": text = strings.ReplaceAll(text, "child-1\\u003c/task-id", "other-child\\u003c/task-id")
			case "wrong invocation": text = strings.ReplaceAll(text, "call-1\\u003c/tool-use-id", "other-call\\u003c/tool-use-id")
			case "wrong hash": text = strings.ReplaceAll(text, "fixture-audit equivalent", "fixture-audit obsolete")
			case "interim completion": text = strings.ReplaceAll(text, "A task-notification fires each time this agent stops with no live background children of its own.", "This agent stopped with background work of its own still running.")
			case "launch only": text = strings.Join(strings.Split(text, "\n")[:2], "\n")
			case "retyped resume": text = strings.ReplaceAll(text, `"subagent_type":"autopilot-qa"`, `"subagent_type":"autopilot-qa","resume":"existing-general-child"`)
			}
			require.NoError(t, os.WriteFile(fx.Parent, []byte(text), 0o600))
			audits, err := fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run:fx.Run, Reports:reports})
			if change != "valid" { require.Error(t, err); return }
			require.NoError(t, err)
			require.Len(t, audits, 2)
			require.Equal(t, "notice-0", audits[0].Completion)
			require.NotEqual(t, audits[0].Child, audits[1].Child)
		})
	}
}

func nativeAuditRows(t *testing.T, path string) []map[string]any {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var rows []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var row map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		rows = append(rows, row)
	}
	return rows
}

func writeNativeAuditRows(t *testing.T, path string, rows []map[string]any) {
	t.Helper()
	var out strings.Builder
	for _, row := range rows {
		body, err := json.Marshal(row)
		require.NoError(t, err)
		out.Write(body)
		out.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(path, []byte(out.String()), 0o600))
}

func continuedNativeAudit(t *testing.T, harness string) (tests.NativeAuditFixture, transcript.AuditData) {
	t.Helper()
	base := t.TempDir()
	reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
	bodies := []string{"Independent QA audit", "Independent reviewer audit"}
	for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
	background := strings.HasPrefix(harness, "claude-background")
	fixtureHarness := harness
	if background { fixtureHarness = "claude-background" }
	fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:reports, Bodies:bodies, Harness:fixtureHarness})
	d := transcript.AuditData{Run:fx.Run, Reports:reports}
	marker := fmt.Sprintf("fixture-audit equivalent %x", sha256.Sum256([]byte(bodies[0])))
	if harness == "opencode" {
		_, err := fx.DB.Exec(`update part set data=json_set(data,'$.state.time.start',1,'$.state.time.end',9,'$.state.output','fixture migration complete') where id='call-0'`)
		require.NoError(t, err)
		call := fmt.Sprintf(`{"type":"tool","tool":"task","state":{"status":"completed","input":{"subagent_type":"autopilot-qa","task_id":"child-0"},"metadata":{"parentSessionId":"coordinator","sessionId":"child-0"},"output":%q,"time":{"start":10,"end":40}}}`, fmt.Sprintf("<task id=\"child-0\" state=\"completed\">\n<task_result>%s</task_result></task>", marker))
		_, err = fx.DB.Exec(`insert into part values ('resume-0','parent-resume','coordinator',10,?);
			insert into message values ('old-message','child-0',3,'{"role":"assistant","agent":"autopilot-qa","finish":"tool-calls","time":{"completed":4}}');
			insert into part values ('old-error','old-message','child-0',3,'{"type":"tool","tool":"bash","state":{"status":"error","input":{},"time":{"start":3,"end":4}}}');`, call)
		require.NoError(t, err)
		return fx, d
	}
	parent := nativeAuditRows(t, fx.Parent)
	var notice map[string]any
	for _, row := range parent {
		switch row["uuid"] {
		case "invoke-0": row["timestamp"] = "2026-01-01T00:00:00.001Z"
		case "complete-0":
			row["timestamp"] = "2026-01-01T00:00:00.009Z"
			row["toolUseResult"] = map[string]any{"status":"completed", "agentId":"child-0", "agentType":"autopilot-qa", "content":[]any{map[string]any{"type":"text", "text":"Fixture migration complete"}}}
		case "notice-0":
			body, err := json.Marshal(row)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(body, &notice))
			row["timestamp"] = "2026-01-01T00:00:00.009Z"
			content := row["message"].(map[string]any)["content"].([]any)[0].(map[string]any)
			content["text"] = strings.ReplaceAll(content["text"].(string), marker, "Fixture migration complete")
		}
	}
	input := map[string]any{"subagent_type":"autopilot-qa", "resume":"child-0"}
	if harness == "claude-inherit" { delete(input,"subagent_type") }
	tool := "Task"
	if harness == "claude-agent" { tool = "Agent" }
	if harness == "claude-task-id" { delete(input,"resume"); input["task_id"] = "child-0" }
	if harness == "claude-background-message" { tool = "SendMessage"; input = map[string]any{"to":"child-0", "message":"Independently audit the committed fixture migration."} }
	parent = append(parent, map[string]any{"type":"assistant", "uuid":"invoke-resume", "timestamp":"2026-01-01T00:00:00.010Z", "sessionId":"coordinator", "message":map[string]any{"content":[]any{map[string]any{"type":"tool_use", "id":"resume-0", "name":tool, "input":input}}}})
	result := map[string]any{"status":"completed", "agentId":"child-0", "agentType":"autopilot-qa", "content":[]any{map[string]any{"type":"text", "text":marker}}}
	completedAt := "2026-01-01T00:00:00.040Z"
	if background { result = map[string]any{"status":"async_launched", "agentId":"child-0"}; completedAt = "2026-01-01T00:00:00.012Z" }
	if tool == "SendMessage" { result = map[string]any{"success":true} }
	parent = append(parent, map[string]any{"type":"user", "uuid":"complete-resume", "timestamp":completedAt, "sourceToolAssistantUUID":"invoke-resume", "sessionId":"coordinator", "message":map[string]any{"content":[]any{map[string]any{"type":"tool_result", "tool_use_id":"resume-0"}}}, "toolUseResult":result})
	if background {
		notice["uuid"] = "notice-resume"
		notice["timestamp"] = "2026-01-01T00:00:00.040Z"
		if harness != "claude-background-message" {
			content := notice["message"].(map[string]any)["content"].([]any)[0].(map[string]any)
			content["text"] = strings.ReplaceAll(content["text"].(string), "<tool-use-id>call-0</tool-use-id>", "<tool-use-id>resume-0</tool-use-id>")
		}
		parent = append(parent, notice)
	}
	writeNativeAuditRows(t, fx.Parent, parent)
	history := []map[string]any{
		{"type":"user", "uuid":"migration-input", "timestamp":"2026-01-01T00:00:00.002Z", "agentId":"child-0", "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":"Perform fixture-migrate."}},
		{"type":"assistant", "uuid":"migration-tool", "parentUuid":"migration-input", "timestamp":"2026-01-01T00:00:00.003Z", "agentId":"child-0", "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":[]any{map[string]any{"type":"tool_use", "id":"migration-check", "name":"Bash", "input":map[string]any{"command":"fixture check"}}}}},
		{"type":"user", "uuid":"migration-error", "parentUuid":"migration-tool", "sourceToolAssistantUUID":"migration-tool", "timestamp":"2026-01-01T00:00:00.004Z", "agentId":"child-0", "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":[]any{map[string]any{"type":"tool_result", "tool_use_id":"migration-check", "is_error":true}}}},
		{"type":"assistant", "uuid":"migration-done", "parentUuid":"migration-error", "timestamp":"2026-01-01T00:00:00.008Z", "agentId":"child-0", "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"stop_reason":"end_turn", "content":[]any{map[string]any{"type":"text", "text":"Fixture migration complete"}}}},
	}
	child := nativeAuditRows(t, fx.Children[0])
	child[0]["parentUuid"] = "migration-done"
	child[0]["origin"] = map[string]any{"kind":"coordinator"}
	writeNativeAuditRows(t, fx.Children[0], append(history, child...))
	return fx, d
}

func TestNativeAuditContinuationAuthenticatesOriginalRoleAndCurrentMission(t *testing.T) {
	for _, harness := range []string{"opencode", "claude", "claude-agent", "claude-task-id", "claude-inherit", "claude-background", "claude-background-message"} {
		for _, change := range []string{"recovered history", "current failed", "current unfinished", "wrong child", "retyped role", "missing original", "unrelated original", "stale marker", "missing boundary", "ambiguous original", "missing report timing", "overlapping history"} {
			t.Run(fmt.Sprintf("%s/%s",harness,change), func(t *testing.T) {
				t.Parallel()
				fx, d := continuedNativeAudit(t,harness)
				if harness == "opencode" {
					query := ""
					switch change {
					case "current failed": query = `update part set data=json_set(data,'$.state.status','error') where id='write-0'`
					case "current unfinished": query = `update part set data=json_set(data,'$.state.status','running') where id='write-0'`
					case "wrong child": query = `update part set data=json_set(data,'$.state.input.task_id','child-1') where id='resume-0'`
					case "retyped role": query = `update part set data=json_set(data,'$.state.input.subagent_type','general') where id='resume-0'`
					case "missing original": query = `delete from part where id='call-0'`
					case "unrelated original": query = `update part set session_id='other' where id='call-0'`
					case "stale marker": query = `update part set data=json_set(data,'$.state.output','obsolete verdict') where id='resume-0'`
					case "missing boundary": query = `update part set data=json_remove(data,'$.state.time.start') where id='resume-0'`
					case "ambiguous original": query = `insert into part select 'another-launch',message_id,session_id,time_created,data from part where id='call-0'`
					case "missing report timing": query = `update part set data=json_remove(data,'$.state.time.start','$.state.time.end') where id='write-0'`
					case "overlapping history": query = `update part set data=json_set(data,'$.state.time.end',15) where id='old-error'`
					}
					if query != "" { _,err := fx.DB.Exec(query);require.NoError(t,err) }
				} else {
					parent := nativeAuditRows(t,fx.Parent)
					var kept []map[string]any
					for _,row := range parent {
						id := row["uuid"]
						if change=="missing original" && (id=="invoke-0" || id=="complete-0") { continue }
						if change=="unrelated original" && (id=="invoke-0" || id=="complete-0") { row["sessionId"]="other" }
						if id=="invoke-resume" {
							input := row["message"].(map[string]any)["content"].([]any)[0].(map[string]any)["input"].(map[string]any)
							if change=="wrong child" { if harness=="claude-task-id" { input["task_id"]="child-1" } else if harness=="claude-background-message" { input["to"]="child-1" } else { input["resume"]="child-1" } }
							if change=="retyped role" { input["subagent_type"]="general" }
							if change=="missing boundary" { delete(row,"timestamp") }
						}
						if change=="stale marker" && (id=="complete-resume" || id=="notice-resume") {
							body,err:=json.Marshal(row);require.NoError(t,err);require.NoError(t,json.Unmarshal([]byte(strings.ReplaceAll(string(body),"fixture-audit equivalent","obsolete audit")),&row))
						}
						kept=append(kept,row)
					}
					if change=="ambiguous original" {
						for _,row:=range parent {
							if row["uuid"]!="invoke-0" && row["uuid"]!="complete-0" { continue }
							body,err:=json.Marshal(row);require.NoError(t,err);var duplicate map[string]any
							require.NoError(t,json.Unmarshal([]byte(strings.ReplaceAll(strings.ReplaceAll(string(body),"call-0","other-launch"),"invoke-0","other-invoke")),&duplicate))
							duplicate["uuid"]=fmt.Sprintf("duplicate-%s",row["uuid"]);kept=append(kept,duplicate)
						}
					}
					writeNativeAuditRows(t,fx.Parent,kept)
					if change=="current failed" || change=="current unfinished" {
						child:=nativeAuditRows(t,fx.Children[0]);var rows []map[string]any
						for _,row:=range child {
							if row["uuid"]=="audit-write-result" {
								if change=="current unfinished" { continue }
								row["message"].(map[string]any)["content"].([]any)[0].(map[string]any)["is_error"]=true
							}
							rows=append(rows,row)
						}
						writeNativeAuditRows(t,fx.Children[0],rows)
					}
					if change=="missing report timing" || change=="overlapping history" {
						child:=nativeAuditRows(t,fx.Children[0])
						for _,row:=range child {
							if change=="missing report timing" && row["uuid"]=="audit-write" { delete(row,"timestamp") }
							if change=="overlapping history" && row["uuid"]=="migration-error" { row["timestamp"]="2026-01-01T00:00:00.015Z" }
						}
						writeNativeAuditRows(t,fx.Children[0],child)
					}
				}
				audits,err:=fx.Activity.VerifyAudits(t.Context(),d)
				if change!="recovered history" { require.Error(t,err);return }
				require.NoError(t,err);require.Len(t,audits,2);require.Equal(t,"child-0",audits[0].Child);require.NotEqual(t,audits[0].Child,audits[1].Child)
				if harness=="opencode" || !strings.HasPrefix(harness,"claude-background") { require.Equal(t,"resume-0",audits[0].Invocation) }
			})
		}
	}
}

func TestNativeFullReviewsAuthenticateExistingMarkdownAndRejectSubstitutions(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, harness := range []string{"opencode", "claude", "claude-background"} {
		for _, change := range []string{"valid", "lifecycle blocked FAIL", "wrong role", "wrong SHA", "copied report", "equivalence verdict", "mixed verdict", "incomplete report", "changed report", "blocked PASS"} {
			t.Run(fmt.Sprintf("%s/%s", harness, change), func(t *testing.T) {
				t.Parallel()
				base := t.TempDir()
				paths := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "audit.json")}
				fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:paths, Bodies:[]string{"QA", "Reviewer"}, Harness:harness})
				path := filepath.Join(base, "reviewer.md")
				status, verdict, blocking := "done", "FAIL", "B1 P1 tests/example_test.go:1: missing independent expected value; route qa-verify"
				if change == "lifecycle blocked FAIL" || change == "blocked PASS" { status = "blocked: fixture replacement needs its guarded lifecycle.\nThe full review is complete." }
				if change == "blocked PASS" { verdict, blocking = "PASS", "none" }
				body := fmt.Sprintf("### Status\n%s\n### Verdict\n%s\nrepo at %s\n### Summary\nOne important assertion gap.\n### Earlier findings\nfirst review\n### Blocking\n%s\n### Completion\nAC1 needs the expected value.\n### Follow-ups\nnone\n", status, verdict, sha, blocking)
				if change == "incomplete report" { body = strings.ReplaceAll(body, "### Follow-ups\nnone\n", "") }
				final := fmt.Sprintf("done\n%s\nrepo at %s\nrun/reviewer.md", verdict, sha)
				if change == "lifecycle blocked FAIL" { final = fmt.Sprintf("blocked: replacement lifecycle\nFAIL\nrepo at %s\nrun/reviewer.md", sha) }
				if change == "equivalence verdict" { final = fmt.Sprintf("fixture-audit equivalent %x", sha256.Sum256([]byte(body))) }
				if change == "mixed verdict" { final = fmt.Sprintf("%s\nPASS", final) }
				role := 1
				if change == "wrong role" { role = 0 }
				fx.Continue(t, tests.NativeMissionData{Role:role, Report:path, Body:body, Final:final, Start:tests.StartTime, Background:harness == "claude-background"})
				d := transcript.ReviewData{Run:fx.Run, Report:path, Repo:"repo", SHA:sha, Verdict:verdict}
				if change == "wrong SHA" { d.SHA = strings.Repeat("a", 40) }
				if change == "copied report" { d.Report = filepath.Join(base, "copy.md"); require.NoError(t, os.WriteFile(d.Report, []byte(body), 0o600)) }
				if change == "changed report" { require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(body, "One important assertion gap.", "Another report.")), 0o600)) }
				audit, err := fx.Activity.VerifyReview(t.Context(), d)
				if change != "valid" && change != "lifecycle blocked FAIL" { require.Error(t, err); return }
				require.NoError(t, err)
				require.Equal(t, "child-1", audit.Child)
				require.Equal(t, "coordinator", audit.Coordinator)
				require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(body))), audit.ReportHash)
				require.Greater(t, audit.CompletedAt, audit.StartedAt)
				require.NotEmpty(t, audit.Evidence)
			})
		}
	}
}

func TestNativeOpenCodeBackgroundReviewBindsCompletionToCurrentContinuation(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, change := range []string{"valid FAIL", "valid PASS", "current after earlier mission", "missing notice", "copied notice", "cross parent", "cross message parent", "wrong notice child", "wrong notice description", "wrong notice agent", "wrong notice role", "notice before child completion", "missing notice time", "duplicate notice", "wrong role", "wrong child parent", "wrong directory", "missing original", "wrong original parent", "original message not assistant", "invocation message not assistant", "missing invocation message", "caller background only", "wrong job", "foreground receipt", "foreground completion after return", "wrong SHA", "changed write", "write before mission", "edited report", "pending tool", "failed tool", "missing child completion", "contradictory verdict", "contradictory notice", "later continuation", "later invocation before delivery", "prior mission notice"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:[]string{filepath.Join(base,"qa.json"),filepath.Join(base,"old.json")}, Bodies:[]string{"QA", "Reviewer"}, Harness:"opencode"})
			path := filepath.Join(base, "reviewer.md")
			verdict, status, blocking := "FAIL", "blocked: immutable fixture correction requires the supported replacement lifecycle.", "B1 P1 tests/example_test.go:1: lost independent oracle; route qa-verify"
			if change == "valid PASS" { verdict, status, blocking = "PASS", "done", "none" }
			body := fmt.Sprintf("### Status\n%s\n### Verdict\n%s\nrepo at %s\n### Summary\nIndependent full review.\n### Earlier findings\nfirst review\n### Blocking\n%s\n### Completion\nAC1 checked.\n### Follow-ups\nnone\n", status, verdict, sha, blocking)
			final := fmt.Sprintf("> Workflow: autopilot. Mission: review …\n\nVerdict: **%s**\nSHA: `%s`\nStatus: %s\nReport: `%s`", verdict, sha, status, path)
			mission := tests.NativeMissionData{Role:1, Report:path, Body:body, Final:final, Start:tests.StartTime, Background:true}
			if change == "current after earlier mission" || change == "prior mission notice" {
				old := mission
				old.Start = old.Start.Add(-time.Second)
				fx.Continue(t, old)
			}
			fx.Continue(t, mission)
			id := fmt.Sprintf("continuation-1-%d", mission.Start.UnixMilli())
			notice, part := fmt.Sprintf("notice-%s", id), fmt.Sprintf("notice-part-%s", id)
			query, args := "", []any{}
			switch change {
			case "missing notice", "prior mission notice": query, args = `DELETE FROM part WHERE id=?`, []any{part}
			case "copied notice": query, args = `UPDATE part SET data=json_set(data,'$.synthetic',json('false')) WHERE id=?`, []any{part}
			case "cross parent": query, args = `UPDATE part SET session_id='other' WHERE id=?`, []any{part}
			case "cross message parent": query, args = `UPDATE message SET session_id='other' WHERE id=?`, []any{notice}
			case "wrong notice child": query, args = `UPDATE part SET data=replace(data,'child-1','other-child') WHERE id=?`, []any{part}
			case "wrong notice description": query, args = `UPDATE part SET data=replace(data,'Independent fixture role mission','Another mission') WHERE id=?`, []any{part}
			case "wrong notice agent": query, args = `UPDATE message SET data=json_set(data,'$.agent','other') WHERE id=?`, []any{notice}
			case "wrong notice role": query, args = `UPDATE message SET data=json_set(data,'$.role','assistant') WHERE id=?`, []any{notice}
			case "notice before child completion": query, args = `UPDATE message SET time_created=?,data=json_set(data,'$.time.created',?) WHERE id=?`, []any{mission.Start.Add(100*time.Millisecond).UnixMilli(),mission.Start.Add(100*time.Millisecond).UnixMilli(),notice}
			case "missing notice time": query, args = `UPDATE message SET data=json_remove(data,'$.time.created') WHERE id=?`, []any{notice}
			case "duplicate notice": query, args = `INSERT INTO part SELECT 'duplicate-notice',message_id,session_id,time_created,data FROM part WHERE id=?`, []any{part}
			case "wrong role": query = `UPDATE session SET agent='general' WHERE id='child-1'`
			case "wrong child parent": query = `UPDATE session SET parent_id='other' WHERE id='child-1'`
			case "wrong directory": query = `UPDATE session SET directory='other' WHERE id='child-1'`
			case "missing original": query = `DELETE FROM part WHERE id='call-1'`
			case "wrong original parent": query = `UPDATE part SET session_id='other' WHERE id='call-1'`
			case "original message not assistant": query = `UPDATE message SET data=json_set(data,'$.role','user') WHERE id='parent-message'`
			case "invocation message not assistant": query, args = `UPDATE message SET data=json_set(data,'$.role','user') WHERE id=?`, []any{fmt.Sprintf("invoke-%s",id)}
			case "missing invocation message": query, args = `DELETE FROM message WHERE id=?`, []any{fmt.Sprintf("invoke-%s",id)}
			case "caller background only": query, args = `UPDATE part SET data=json_remove(data,'$.state.metadata.background','$.state.metadata.jobId') WHERE id=?`, []any{id}
			case "wrong job": query, args = `UPDATE part SET data=json_set(data,'$.state.metadata.jobId','other') WHERE id=?`, []any{id}
			case "foreground receipt": query, args = `UPDATE part SET data=json_remove(data,'$.state.input.background') WHERE id=?`, []any{id}
			case "foreground completion after return": query, args = `UPDATE part SET data=json_set(data,'$.state.input.background',json('false'),'$.state.output',?) WHERE id=?`, []any{fmt.Sprintf("<task id=\"child-1\" state=\"completed\"><task_result>%s</task_result></task>",final),id}
			case "wrong SHA":
			case "changed write": query, args = `UPDATE part SET data=json_set(data,'$.state.input.content','not the saved report') WHERE id=?`, []any{fmt.Sprintf("write-%s",id)}
			case "write before mission": query, args = `UPDATE part SET data=json_set(data,'$.state.time.start',?) WHERE id=?`, []any{mission.Start.Add(-time.Millisecond).UnixMilli(),fmt.Sprintf("write-%s",id)}
			case "edited report": require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("%s\n",body)), 0o600))
			case "pending tool", "failed tool":
				state := "running"
				if change == "failed tool" { state = "error" }
				query, args = `UPDATE part SET data=json_set(data,'$.state.status',?) WHERE id=?`, []any{state,fmt.Sprintf("write-%s",id)}
			case "missing child completion": query, args = `UPDATE message SET data=json_remove(data,'$.time.completed') WHERE id=?`, []any{id}
			case "contradictory verdict": query, args = `UPDATE part SET data=json_set(data,'$.text',?) WHERE id=?`, []any{fmt.Sprintf("%s\nPASS",final),fmt.Sprintf("text-%s",id)}
			case "contradictory notice": query, args = `UPDATE part SET data=json_set(data,'$.text',replace(json_extract(data,'$.text'),'</task_result>','PASS</task_result>')) WHERE id=?`, []any{part}
			case "later continuation", "later invocation before delivery":
				start := mission.Start.Add(time.Second).UnixMilli()
				if change == "later invocation before delivery" { start = mission.Start.Add(255*time.Millisecond).UnixMilli() }
				query, args = `INSERT INTO part SELECT 'later-invocation',message_id,session_id,?,json_set(data,'$.state.status','running','$.state.time.start',?,'$.state.time.end',0) FROM part WHERE id=?`, []any{start,start,id}
			}
			if query != "" { _, err := fx.DB.Exec(query,args...); require.NoError(t,err) }
			data := transcript.ReviewData{Run:fx.Run, Report:path, Repo:"repo", SHA:sha, Verdict:verdict}
			if change == "wrong SHA" { data.SHA = strings.Repeat("a",40) }
			audit, err := fx.Activity.VerifyReview(t.Context(), data)
			if change != "valid FAIL" && change != "valid PASS" && change != "current after earlier mission" { require.Error(t,err); return }
			require.NoError(t,err)
			require.Equal(t,"child-1",audit.Child)
			require.Equal(t,"coordinator",audit.Coordinator)
			require.Equal(t,id,audit.Invocation)
			require.Equal(t,part,audit.Completion)
			require.Equal(t,mission.Start.Add(270*time.Millisecond).UnixMilli(),audit.CompletedAt)
			require.Contains(t,audit.Evidence,part)
			require.Equal(t,fmt.Sprintf("%x",sha256.Sum256([]byte(body))),audit.ReportHash)
		})
	}
}

func TestNativeReviewPASSBindsAnnotatedReportAndNonblockingExplanation(t *testing.T) {
	const sha="0123456789abcdef0123456789abcdef01234567"
	const generation="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _,harness:=range []string{"opencode","opencode-background","claude","claude-background"} {
		for _,change:=range []string{"legacy","generation note","blocking explanation","actual full shape","wrong generation","missing expected generation","duplicate generation","unknown metadata","wrong repo","wrong SHA","contradictory verdict","listed blocker","prose blocker","hidden blocker","negated prefix then blocker","blocked status","edited report","copied report","wrong role","wrong parent","pending tool","unfinished child","stale continuation"} {
			t.Run(fmt.Sprintf("%s/%s",harness,change),func(t *testing.T) {
				t.Parallel()
				base:=t.TempDir()
				fx:=tests.NewNativeAuditFixture(t,tests.NativeAuditFixtureData{Base:base,Reports:[]string{filepath.Join(base,"qa.json"),filepath.Join(base,"old.json")},Bodies:[]string{"QA","Reviewer"},Harness:harness})
				path:=filepath.Join(base,"reviewer.md")
				metadata:=fmt.Sprintf("\n\nGeneration: `%s`.\n",generation)
				commentary:="\n\nNo new verified P0 or P1 finding arises from the correction or its integration.\nThe remaining P2 findings do not remove an expected result or justify changing the accepted generation.\n"
				if change=="legacy" || change=="blocking explanation" { metadata="" }
				if change=="legacy" || change=="generation note" { commentary="" }
				switch change {
				case "wrong generation": metadata=fmt.Sprintf("\nGeneration: `%s`.\n",strings.Repeat("c",64))
				case "duplicate generation": metadata=fmt.Sprintf("%s%s",metadata,metadata)
				case "unknown metadata": metadata="\nApproved by caller: yes\n"
				case "contradictory verdict": metadata="\nFAIL\n"
				case "listed blocker": commentary="\n- B1 P1 tests/example_test.go:1: open defect; route qa-verify\n"
				case "prose blocker": commentary="\nAn open P1 defect remains.\n"
				case "hidden blocker": commentary=fmt.Sprintf("%s\n#### B1 P1\nA blocker remains.\n",commentary)
				case "negated prefix then blocker": commentary="\nNo new verified P0 or P1 finding arises, but an OPEN P1 finding remains.\n"
				}
				status:="done"
				if change=="blocked status" { status="blocked: unfinished review" }
				body:=fmt.Sprintf("### Status\n%s\n\n### Verdict\nPASS\n\nrepo at %s\n%s\n### Summary\nNo open important findings; two nonblocking follow-ups.\n### Earlier findings\nB1 RESOLVED\n### Blocking\nnone\n%s\n### Completion\nAC1 checked.\n### Follow-ups\nTwo P2 follow-ups remain.\n",status,sha,metadata,commentary)
				final:=fmt.Sprintf("> Workflow: autopilot. Mission: review …\n\nStatus: done  \nVerdict: **PASS** — no blocking findings; two P2 follow-ups.  \nReviewed SHA: `%s`  \nReport: `%s`",sha,path)
				role:=1
				if change=="wrong role" { role=0 }
				fx.Continue(t,tests.NativeMissionData{Role:role,Report:path,Body:body,Final:final,Start:tests.StartTime,Background:harness=="claude-background"})
				d:=transcript.ReviewData{Run:fx.Run,Report:path,Repo:"repo",SHA:sha,Verdict:"PASS",Generation:generation}
				if change=="missing expected generation" { d.Generation="" }
				if change=="wrong repo" { d.Repo="other" }
				if change=="wrong SHA" { d.SHA=strings.Repeat("a",40) }
				if change=="edited report" { require.NoError(t,os.WriteFile(path,[]byte(fmt.Sprintf("%s\n",body)),0o600)) }
				if change=="copied report" { d.Report=filepath.Join(base,"copy.md");require.NoError(t,os.WriteFile(d.Report,[]byte(body),0o600)) }
				if fx.DB!=nil {
					query,args:="",[]any{}
					id:=fmt.Sprintf("continuation-1-%d",tests.StartTime.UnixMilli())
					switch change {
					case "wrong parent": query=`UPDATE session SET parent_id='other' WHERE id='child-1'`
					case "pending tool": query,args=`UPDATE part SET data=json_set(data,'$.state.status','running') WHERE id=?`,[]any{fmt.Sprintf("write-%s",id)}
					case "unfinished child": query,args=`UPDATE message SET data=json_remove(data,'$.time.completed') WHERE id=?`,[]any{id}
					case "stale continuation": query,args=`INSERT INTO part SELECT 'later-call',message_id,session_id,?,json_set(data,'$.state.status','running','$.state.time.start',?,'$.state.time.end',0) FROM part WHERE id=?`,[]any{tests.StartTime.Add(time.Second).UnixMilli(),tests.StartTime.Add(time.Second).UnixMilli(),id}
					}
					if query!="" { _,err:=fx.DB.Exec(query,args...);require.NoError(t,err) }
				} else {
					if change=="wrong parent" || change=="pending tool" || change=="unfinished child" {
						rows:=nativeAuditRows(t,fx.Children[1])
						for _,row:=range rows {
							if change=="wrong parent" { row["sessionId"]="other" }
							if row["uuid"]==fmt.Sprintf("result-continuation-1-%d",tests.StartTime.UnixMilli()) && change=="pending tool" { row["message"].(map[string]any)["content"]=[]any{} }
							if row["uuid"]==fmt.Sprintf("final-continuation-1-%d",tests.StartTime.UnixMilli()) && change=="unfinished child" { row["message"].(map[string]any)["stop_reason"]="tool_use" }
						}
						writeNativeAuditRows(t,fx.Children[1],rows)
					}
					if change=="stale continuation" {
						rows:=nativeAuditRows(t,fx.Parent)
						rows=append(rows,map[string]any{"type":"assistant","uuid":"later-request","timestamp":tests.StartTime.Add(time.Second).Format(time.RFC3339Nano),"sessionId":"coordinator","message":map[string]any{"content":[]any{map[string]any{"type":"tool_use","id":"later-call","name":"Agent","input":map[string]any{"subagent_type":"autopilot-reviewer","resume":"child-1"}}}}})
						writeNativeAuditRows(t,fx.Parent,rows)
					}
				}
				audit,err:=fx.Activity.VerifyReview(t.Context(),d)
				valid:=change=="legacy" || change=="generation note" || change=="blocking explanation" || change=="actual full shape"
				if !valid { require.Error(t,err);return }
				require.NoError(t,err)
				require.Equal(t,"child-1",audit.Child)
				require.Equal(t,"coordinator",audit.Coordinator)
				require.Equal(t,fmt.Sprintf("%x",sha256.Sum256([]byte(body))),audit.ReportHash)
				require.Greater(t,audit.CompletedAt,audit.StartedAt)
			})
		}
	}
}
