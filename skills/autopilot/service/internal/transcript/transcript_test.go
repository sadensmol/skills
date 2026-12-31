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

func TestOpenCodeV2Store_HoldsTheRecordedToolCallsAndSubagentNotices(t *testing.T) {
	db, err := sql.Open("sqlite", tests.NewOpenCodeV2Store(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	rows, err := db.QueryContext(t.Context(), `select distinct json_extract(data, '$.name') from session_part where type = 'tool' order by 1`)
	require.NoError(t, err)
	var tools []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		tools = append(tools, name)
	}
	require.NoError(t, rows.Err())
	var notices int
	require.NoError(t, db.QueryRowContext(t.Context(), `select count(*) from session_message
		where type = 'synthetic' and json_extract(data, '$.text') like '<background-result kind="subagent"%'`).Scan(&notices))

	require.Equal(t, []string{"read", "shell", "subagent"}, tools)
	require.Equal(t, 2, notices)
}

func TestOpenCodeStore_ReadsTheRecordedGoogleSubagentRecordLikeAnyProvider(t *testing.T) {
	const parent, child = "ses_d81bf1970ffe8nGTmOGMIjf6ng", "ses_d81bf040effeVG6bFJHjZumVUD"
	path := tests.NewOpenCodeV2Store(t)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var provider string
	require.NoError(t, db.QueryRow(`select json_extract(model, '$.providerID') from session_v2 where id = ?`, parent).Scan(&provider))

	calls, err := transcript.OpenCodeSubagentCalls(t.Context(), path, parent)
	require.NoError(t, err)
	notices, err := transcript.OpenCodeNotices(t.Context(), path, parent)
	require.NoError(t, err)

	require.Equal(t, "google-ai-plan", provider)
	require.Len(t, calls, 2)
	for i, want := range []struct{ id, resume string; created, completed int64 }{
		{id: "call_12191682382711569965", created: 1797414514974, completed: 1797414517752},
		{id: "call_3353641709319338991", resume: child, created: 1797414534341, completed: 1797414537507},
	} {
		agent, _ := calls[i].InputText("agent")
		resume, _ := calls[i].InputText("sessionID")
		require.Equal(t, want.id, calls[i].ID)
		require.Equal(t, "completed", calls[i].Status)
		require.Equal(t, child, calls[i].Child)
		require.Equal(t, "explore", agent)
		require.Equal(t, want.resume, resume)
		require.Equal(t, want.created, calls[i].Created)
		require.Equal(t, want.completed, calls[i].Completed)
	}
	require.Len(t, notices, 2)
	for i, reply := range []string{"pong", "pong2"} {
		require.Equal(t, child, notices[i].Metadata.ChildID)
		require.Equal(t, "subagent", notices[i].Metadata.Source)
		require.Equal(t, fmt.Sprintf("<background-result kind=\"subagent\" sessionID=\"%s\" state=\"completed\" description=\"%s\">\n%s\n</background-result>", child, notices[i].Description, reply), notices[i].Text)
	}
}

func TestActivity_OpenCodeTracksTheCurrentWorkersWithoutCountingHealthChurn(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	db, a := activityStore(t)
	for _, session := range []tests.OpenCodeV2Session{
		{ID: "old", Directory: base, Created: 1},
		{ID: "parent", Directory: base, Created: 2},
		{ID: "builder", Parent: "parent", Directory: base, Created: 3},
		{ID: "other", Directory: "/elsewhere", Created: 4},
	} {
		tests.AddOpenCodeV2Session(t, db, session)
	}
	read := func(path string) tests.OpenCodeV2ToolData {
		return tests.OpenCodeV2ToolData{Name: "read", Status: "completed", Input: map[string]any{"path": path}}
	}
	for _, call := range []activityToolData{
		{session: "old", id: "old-running", updated: 9000, tool: shellCall("running", "make test")},
		{session: "builder", id: "work", updated: 2000, tool: tests.OpenCodeV2ToolData{Name: "edit", Status: "completed", Input: map[string]any{"path": "repo/source.go"}}},
		{session: "parent", id: "wait", updated: 8000, tool: tests.OpenCodeV2ToolData{Name: "subagent", Status: "running"}},
		{session: "parent", id: "inbox", updated: 9000, tool: shellCall("running", "autopilot inbox wait --run ACM-9")},
		{session: "parent", id: "status", updated: 9000, tool: read("run/status.json")},
		{session: "parent", id: "skill", updated: 9000, tool: tests.OpenCodeV2ToolData{Name: "skill", Status: "completed"}},
		{session: "parent", id: "todo", updated: 9000, tool: tests.OpenCodeV2ToolData{Name: "todo", Status: "completed"}},
		{session: "parent", id: "report-read", updated: 9000, tool: read("run/builder-1.md")},
		{session: "parent", id: "log-write", updated: 9000, tool: tests.OpenCodeV2ToolData{Name: "write", Status: "completed", Input: map[string]any{"path": "run/run-log.md"}}},
		{session: "parent", id: "log-shell", updated: 9000, tool: shellCall("completed", "cat run/run-log.md")},
		{session: "other", id: "unrelated", updated: 9000, tool: tests.OpenCodeV2ToolData{Name: "edit", Status: "completed"}},
	} {
		addActivityTool(t, db, call)
	}
	tests.AddOpenCodeV2Part(t, db, tests.OpenCodeV2Part{Message: "message-text", Session: "parent", Created: 9000, Data: map[string]any{"type": "text", "text": "I received the health nudge"}})

	p, err := a.Progress(t.Context(), base, "")

	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(2000), p.At)
	require.False(t, p.Busy, "a stale worker wait is not active work")
	_, err = db.Exec(`update session_part set time_updated = 10000 where call_id = 'work'`)
	require.NoError(t, err)
	p, err = a.Progress(t.Context(), base, "")
	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(10000), p.At)
	addActivityTool(t, db, activityToolData{session: "builder", id: "proof", updated: 11000, tool: shellCall("running", "make test")})
	p, err = a.Progress(t.Context(), base, "")
	require.NoError(t, err)
	require.True(t, p.Busy)
	_, err = db.Exec(`update session_part set time_updated = 12000, data = json_set(data, '$.state.status', 'completed') where call_id = 'proof'`)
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
				base := physicalTempDir(t)
				reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
				bodies := []string{`{"verdict":"equivalent","audit":"QA inspects exact assertions"}`, `{"verdict":"equivalent","audit":"Reviewer independently inspects expectations"}`}
				for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
				fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base: base, Reports: reports, Bodies: bodies, Harness: harness})
				if harness == "opencode" {
					query := ""
					switch change {
					case "caller role": query = `update session_part set data=json_set(data,'$.state.input.agent','general') where call_id='call-1'`
					case "same child": query = `update session_part set data=json_set(data,'$.state.metadata.sessionID','child-0') where call_id='call-1'`
					case "wrong parent": query = `update session_v2 set parent_id='other' where id='child-1'`
					case "missing completion": query = `update session_part set data=json_set(data,'$.state.status','running') where call_id='call-1'`
					case "failed write": query = `update session_part set data=json_set(data,'$.state.status','error') where call_id='write-1'`
					case "changed content": query = `update session_part set data=json_set(data,'$.state.input.content','forged') where call_id='write-1'`
					case "stale final": query = `update session_part set data=json_set(data,'$.text','old verdict') where message_id='final-1' and type='text'`
					case "pending child": query = `update session_message set data=json_set(data,'$.time.completed',null) where id='final-1'`
					case "mixed final": query = `insert into session_part values ('final-1','child-1',1,'text',null,250,250,'{"type":"text","text":"not equivalent"}')`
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
				base := physicalTempDir(t)
				reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
				bodies := []string{"QA audit", "Reviewer audit"}
				for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
				fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base: base, Reports: reports, Bodies: bodies, Harness: harness})
				if harness == "opencode" {
					_, err := fx.DB.Exec(`update session_part set data=replace(data,'fixture-audit equivalent',?1); update session_message set data=replace(data,'fixture-audit equivalent',?1)`, fmt.Sprintf("%sfixture-audit equivalent", tc.prefix))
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
			base := physicalTempDir(t)
			reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
			bodies := []string{"QA audit", "Reviewer audit"}
			for i, path := range reports { require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600)) }
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:reports, Bodies:bodies, Harness:"opencode"})
			query := ""
			switch change {
			case "late write": query = `update session_part set data=json_set(data,'$.time.completed',265) where call_id='write-1'`
			case "old completion": query = `update session_message set time_created=254, data=json_set(data,'$.time.created',254) where id='notice-1'`
			case "different child agent": query = `update session_v2 set agent='general' where id='child-1'`
			case "ambiguous coordinator": tests.AddOpenCodeV2Session(t, fx.DB, tests.OpenCodeV2Session{ID:"other", Directory:base, Agent:"main", Created:5})
			case "missing original launch": query = `update session_part set data=json_set(data,'$.state.input.sessionID','child-1') where call_id='call-1'`
			case "completed instant write": query = `update session_part set data=json_set(data,'$.time.created',210) where call_id='write-1'`
			}
			if query != "" { _, err := fx.DB.Exec(query); require.NoError(t, err) }
			_, err := fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run:fx.Run, Reports:reports})
			if change == "completed instant write" { require.NoError(t, err) } else { require.Error(t, err) }
		})
	}
}

func TestNativeOpenCodeAuditsBindOnlyTheWriteOfTheReport(t *testing.T) {
	// GPT models write through the patch tool, every other model through the write tool (OpenCode 2.5.1 model policy)
	const toPatch = `update session_part set data=json_set(data,'$.name','patch','$.state.input',json_object('patchText',?)) where call_id='write-1'`
	cases := map[string]struct {
		query string
		patch func(report string) string
		valid bool
	}{
		"relative path": {query:`update session_part set data=json_set(data,'$.state.input.path',?) where call_id='write-1'`, patch:func(string) string { return "reviewer.json" }, valid:true},
		"other file": {query:`update session_part set data=json_set(data,'$.state.input.path',?) where call_id='write-1'`, patch:func(string) string { return "other.json" }},
		"edited file": {query:`update session_part set data=json_set(data,'$.name','edit','$.state.input',json_object('path',?,'oldString','x','newString','Reviewer audit')) where call_id='write-1'`, patch:func(report string) string { return report }},
		"patch add file": {query:toPatch, patch:func(report string) string { return fmt.Sprintf("*** Begin Patch\n*** Add File: %s\n+Reviewer audit\n*** End Patch", report) }, valid:true},
		"patch relative add file": {query:toPatch, patch:func(string) string { return "*** Begin Patch\n*** Add File: reviewer.json\n+Reviewer audit\n*** End Patch\n" }, valid:true},
		"patch extra file": {query:toPatch, patch:func(report string) string { return fmt.Sprintf("*** Begin Patch\n*** Add File: %s\n+Reviewer audit\n*** Add File: other.json\n+unrelated\n*** End Patch", report) }},
		"patch other file": {query:toPatch, patch:func(string) string { return "*** Begin Patch\n*** Add File: other.json\n+Reviewer audit\n*** End Patch" }},
		"patch update file": {query:toPatch, patch:func(report string) string { return fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-x\n+Reviewer audit\n*** End Patch", report) }},
		"patch without frame": {query:toPatch, patch:func(report string) string { return fmt.Sprintf("*** Add File: %s\n+Reviewer audit", report) }},
		"patch wrong content": {query:toPatch, patch:func(report string) string { return fmt.Sprintf("*** Begin Patch\n*** Add File: %s\n+Reviewer audit two\n*** End Patch", report) }},
		"later patch of the report": {patch:func(report string) string { return fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-Reviewer audit\n+Reviewer audit\n*** End Patch", report) }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := physicalTempDir(t)
			reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
			bodies := []string{"QA audit\n", "Reviewer audit\n"}
			for i, report := range reports { require.NoError(t, os.WriteFile(report, []byte(bodies[i]), 0o600)) }
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:reports, Bodies:bodies, Harness:"opencode"})
			if c.query != "" {
				_, err := fx.DB.Exec(c.query, c.patch(reports[1]))
				require.NoError(t, err)
			} else {
				tests.AddOpenCodeV2Part(t, fx.DB, tests.OpenCodeV2Part{Message:"write-message-1", Session:"child-1", Ordinal:1, Created:212, Updated:218, Data:tests.OpenCodeV2Tool(tests.OpenCodeV2ToolData{ID:"patch-1", Name:"patch", Status:"completed", Input:map[string]any{"patchText":c.patch(reports[1])}, Created:212, Completed:218})})
			}
			_, err := fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run:fx.Run, Reports:reports})
			if c.valid { require.NoError(t, err) } else { require.Error(t, err) }
		})
	}
}

func TestNativeOpenCodeAuditsReadTheVerdictAsOpenCodeReportsIt(t *testing.T) {
	// OpenCode reports the non-empty text parts of the child's last message joined by a blank line
	for name, separator := range map[string]string{"blank line join": "\n\n", "plain join": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := physicalTempDir(t)
			reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
			bodies := []string{"QA audit\n", "Reviewer audit\n"}
			for i, report := range reports { require.NoError(t, os.WriteFile(report, []byte(bodies[i]), 0o600)) }
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:reports, Bodies:bodies, Harness:"opencode"})
			var verdict string
			require.NoError(t, fx.DB.QueryRow(`select json_extract(data,'$.text') from session_part where message_id='final-1' and type='text'`).Scan(&verdict))
			_, err := fx.DB.Exec(`update session_part set data=json_set(data,'$.text','> Report written.') where message_id='final-1' and type='text'`)
			require.NoError(t, err)
			tests.AddOpenCodeV2Part(t, fx.DB, tests.OpenCodeV2Part{Message:"final-1", Session:"child-1", Ordinal:1, Created:260, Data:map[string]any{"type":"text", "text":""}})
			tests.AddOpenCodeV2Part(t, fx.DB, tests.OpenCodeV2Part{Message:"final-1", Session:"child-1", Ordinal:2, Created:260, Data:map[string]any{"type":"text", "text":verdict}})
			tests.AddOpenCodeV2Part(t, fx.DB, tests.OpenCodeV2Part{Message:"final-1", Session:"other", Ordinal:3, Created:260, Data:map[string]any{"type":"text", "text":"Text of another session"}})
			notice := fmt.Sprintf("<background-result kind=\"subagent\" sessionID=\"child-1\" state=\"completed\" description=\"Independent fixture role mission\">\n> Report written.%s%s\n</background-result>", separator, verdict)
			_, err = fx.DB.Exec(`update session_message set data=json_set(data,'$.text',?) where id='notice-1'`, notice)
			require.NoError(t, err)
			_, err = fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run:fx.Run, Reports:reports})
			if separator != "" { require.NoError(t, err) } else { require.Error(t, err) }
		})
	}
}

func TestNativeClaudeBackgroundAuditsRequireStampedCompletionNotices(t *testing.T) {
	for _, change := range []string{"valid", "copied text", "missing producer", "failed status", "wrong task", "wrong invocation", "wrong hash", "interim completion", "launch only", "retyped resume"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			base := physicalTempDir(t)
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

func physicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func continuedNativeAudit(t *testing.T, harness string) (tests.NativeAuditFixture, transcript.AuditData) {
	t.Helper()
	base := physicalTempDir(t)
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
		// the original mission becomes history: a failed check and a reply that is no verdict; the audit is the continuation
		_, err := fx.DB.Exec(`update session_part set data=json_set(data,'$.name','shell','$.state.status','error','$.state.input',json_object('command','fixture check')) where call_id='write-0';
			update session_part set data=json_set(data,'$.text','Fixture migration complete') where message_id='final-0' and type='text';
			update session_message set data=json_set(data,'$.text',replace(json_extract(data,'$.text'),?,'Fixture migration complete')) where id='notice-0'`, marker)
		require.NoError(t, err)
		fx.Continue(t, tests.NativeMissionData{Role:0, Report:reports[0], Body:bodies[0], Final:marker, Start:tests.StartTime})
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
			openCodeContinuation := fmt.Sprintf("continuation-0-%d", tests.StartTime.UnixMilli())
			t.Run(fmt.Sprintf("%s/%s",harness,change), func(t *testing.T) {
				t.Parallel()
				fx, d := continuedNativeAudit(t,harness)
				if harness == "opencode" {
					query := ""
					switch change {
					case "current failed": query = `update session_part set data=json_set(data,'$.state.status','error') where call_id='write-'||?1`
					case "current unfinished": query = `update session_part set data=json_set(data,'$.state.status','running') where call_id='write-'||?1`
					case "wrong child": query = `update session_part set data=json_set(data,'$.state.input.sessionID','child-1') where call_id=?1`
					case "retyped role": query = `update session_part set data=json_set(data,'$.state.input.agent','general') where call_id=?1`
					case "missing original": query = `delete from session_part where call_id='call-0'`
					case "unrelated original": query = `update session_part set session_id='other' where call_id='call-0'`
					case "stale marker": query = `update session_message set data=json_set(data,'$.text',replace(json_extract(data,'$.text'),'fixture-audit equivalent','obsolete verdict')) where id='notice-'||?1`
					case "missing boundary": query = `update session_part set data=json_remove(data,'$.time.created') where call_id=?1`
					case "ambiguous original": query = `insert into session_part select 'another-message',session_id,ordinal,type,'another-launch',time_created,time_updated,json_set(data,'$.id','another-launch') from session_part where call_id='call-0'`
					case "missing report timing": query = `update session_part set data=json_remove(data,'$.time.created','$.time.completed') where call_id='write-'||?1`
					case "overlapping history": query = `update session_part set data=json_set(data,'$.time.completed',?2) where call_id='write-0'`
					}
					if query != "" { _,err := fx.DB.Exec(query,openCodeContinuation,tests.StartTime.UnixMilli()+5);require.NoError(t,err) }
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
				if harness=="opencode" { require.Equal(t,openCodeContinuation,audits[0].Invocation) }
				if harness!="opencode" && !strings.HasPrefix(harness,"claude-background") { require.Equal(t,"resume-0",audits[0].Invocation) }
			})
		}
	}
}

func TestNativeFullReviewsAuthenticateExistingMarkdownAndRejectSubstitutions(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, harness := range []string{"opencode", "claude", "claude-background"} {
		for _, change := range []string{"valid", "lifecycle blocked FAIL", "wrong role", "wrong SHA", "copied report", "equivalence verdict", "mixed verdict", "incomplete report", "changed report", "blocked PASS", "dashed repo line"} {
			t.Run(fmt.Sprintf("%s/%s", harness, change), func(t *testing.T) {
				t.Parallel()
				base := physicalTempDir(t)
				paths := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "audit.json")}
				fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:paths, Bodies:[]string{"QA", "Reviewer"}, Harness:harness})
				path := filepath.Join(base, "reviewer.md")
				status, verdict, blocking := "done", "FAIL", "B1 P1 tests/example_test.go:1: missing independent expected value; route qa-verify"
				if change == "lifecycle blocked FAIL" || change == "blocked PASS" { status = "blocked: fixture replacement needs its guarded lifecycle.\nThe full review is complete." }
				if change == "blocked PASS" { verdict, blocking = "PASS", "none" }
				body := fmt.Sprintf("### Status\n%s\n### Verdict\n%s\nrepo at %s\n### Summary\nOne important assertion gap.\n### Earlier findings\nfirst review\n### Blocking\n%s\n### Completion\nAC1 needs the expected value.\n### Follow-ups\nnone\n", status, verdict, sha, blocking)
				if change == "incomplete report" { body = strings.ReplaceAll(body, "### Follow-ups\nnone\n", "") }
				if change == "dashed repo line" { body = strings.Replace(body, "\nrepo at ", "\n- repo at ", 1) }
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
				if change != "valid" && change != "lifecycle blocked FAIL" && change != "dashed repo line" { require.Error(t, err); return }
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
	for _, change := range []string{"valid FAIL", "valid PASS", "current after earlier mission", "missing notice", "copied notice", "cross parent", "notice for another child", "wrong notice child", "wrong notice description", "wrong notice state", "wrong notice type", "notice before child completion", "missing notice time", "duplicate notice", "wrong role", "wrong child parent", "wrong directory", "missing original", "wrong original parent", "original message not assistant", "invocation message not assistant", "missing invocation message", "call names another child", "failed call", "failed child turn", "missing idle", "wrong SHA", "changed write", "write before mission", "edited report", "pending tool", "failed tool", "missing child completion", "contradictory verdict", "contradictory notice", "later continuation", "later invocation before delivery", "prior mission notice"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			base := physicalTempDir(t)
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base:base, Reports:[]string{filepath.Join(base,"qa.json"),filepath.Join(base,"old.json")}, Bodies:[]string{"QA", "Reviewer"}, Harness:"opencode"})
			path := filepath.Join(base, "reviewer.md")
			verdict, status, blocking := "FAIL", "blocked: immutable fixture correction requires the supported replacement lifecycle.", "B1 P1 tests/example_test.go:1: lost independent oracle; route qa-verify"
			if change == "valid PASS" { verdict, status, blocking = "PASS", "done", "none" }
			body := fmt.Sprintf("### Status\n%s\n### Verdict\n%s\nrepo at %s\n### Summary\nIndependent full review.\n### Earlier findings\nfirst review\n### Blocking\n%s\n### Completion\nAC1 checked.\n### Follow-ups\nnone\n", status, verdict, sha, blocking)
			final := fmt.Sprintf("> Workflow: autopilot. Mission: review …\n\nVerdict: **%s**\nSHA: `%s`\nStatus: %s\nReport: `%s`", verdict, sha, status, path)
			mission := tests.NativeMissionData{Role:1, Report:path, Body:body, Final:final, Start:tests.StartTime}
			if change == "current after earlier mission" || change == "prior mission notice" {
				old := mission
				old.Start = old.Start.Add(-time.Second)
				fx.Continue(t, old)
			}
			fx.Continue(t, mission)
			id := fmt.Sprintf("continuation-1-%d", mission.Start.UnixMilli())
			notice, start := fmt.Sprintf("notice-%s", id), mission.Start.UnixMilli()
			query, args := "", []any{}
			switch change {
			case "missing notice", "prior mission notice": query, args = `DELETE FROM session_message WHERE id=?`, []any{notice}
			case "copied notice": query, args = `UPDATE session_message SET data=json_set(data,'$.metadata.source','user') WHERE id=?`, []any{notice}
			case "cross parent": query, args = `UPDATE session_message SET session_id='other' WHERE id=?`, []any{notice}
			case "notice for another child": query, args = `UPDATE session_message SET data=json_set(data,'$.metadata.childID','other-child') WHERE id=?`, []any{notice}
			case "wrong notice child": query, args = `UPDATE session_message SET data=json_set(data,'$.text',replace(json_extract(data,'$.text'),'child-1','other-child')) WHERE id=?`, []any{notice}
			case "wrong notice description": query, args = `UPDATE session_message SET data=replace(data,'Independent fixture role mission','Another mission') WHERE id=?`, []any{notice}
			case "wrong notice state": query, args = `UPDATE session_message SET data=json_set(data,'$.metadata.state','error') WHERE id=?`, []any{notice}
			case "wrong notice type": query, args = `UPDATE session_message SET type='user' WHERE id=?`, []any{notice}
			case "notice before child completion": query, args = `UPDATE session_message SET time_created=?1,data=json_set(data,'$.time.created',?1) WHERE id=?2`, []any{start+100,notice}
			case "missing notice time": query, args = `UPDATE session_message SET data=json_remove(data,'$.time.created') WHERE id=?`, []any{notice}
			case "duplicate notice": query, args = `INSERT INTO session_message SELECT 'duplicate-notice',session_id,type,seq+1,time_created,time_updated,data FROM session_message WHERE id=?`, []any{notice}
			case "wrong role": query = `UPDATE session_v2 SET agent='general' WHERE id='child-1'`
			case "wrong child parent": query = `UPDATE session_v2 SET parent_id='other' WHERE id='child-1'`
			case "wrong directory": query = `UPDATE session_v2 SET directory='other' WHERE id='child-1'`
			case "missing original": query = `DELETE FROM session_part WHERE call_id='call-1'`
			case "wrong original parent": query = `UPDATE session_part SET session_id='other' WHERE call_id='call-1'`
			case "original message not assistant": query = `UPDATE session_message SET type='user' WHERE id='parent-message'`
			case "invocation message not assistant": query, args = `UPDATE session_message SET type='user' WHERE id=?`, []any{fmt.Sprintf("invoke-%s",id)}
			case "missing invocation message": query, args = `DELETE FROM session_message WHERE id=?`, []any{fmt.Sprintf("invoke-%s",id)}
			case "call names another child": query, args = `UPDATE session_part SET data=json_set(data,'$.state.metadata.sessionID','other-child') WHERE call_id=?`, []any{id}
			case "failed call": query, args = `UPDATE session_part SET data=json_set(data,'$.state.status','error') WHERE call_id=?`, []any{id}
			case "failed child turn": query, args = `UPDATE session_message SET data=json_set(data,'$.outcome','failed') WHERE id=?`, []any{fmt.Sprintf("idle-%s",id)}
			case "missing idle": query, args = `DELETE FROM session_message WHERE id=?`, []any{fmt.Sprintf("idle-%s",id)}
			case "wrong SHA":
			case "changed write": query, args = `UPDATE session_part SET data=json_set(data,'$.state.input.content','not the saved report') WHERE call_id=?`, []any{fmt.Sprintf("write-%s",id)}
			case "write before mission": query, args = `UPDATE session_part SET data=json_set(data,'$.time.created',?) WHERE call_id=?`, []any{start-1,fmt.Sprintf("write-%s",id)}
			case "edited report": require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("%s\n",body)), 0o600))
			case "pending tool", "failed tool":
				state := "running"
				if change == "failed tool" { state = "error" }
				query, args = `UPDATE session_part SET data=json_set(data,'$.state.status',?) WHERE call_id=?`, []any{state,fmt.Sprintf("write-%s",id)}
			case "missing child completion": query, args = `UPDATE session_message SET data=json_remove(data,'$.time.completed') WHERE id=?`, []any{id}
			case "contradictory verdict": query, args = `UPDATE session_part SET data=json_set(data,'$.text',?) WHERE message_id=? AND type='text'`, []any{fmt.Sprintf("%s\nPASS",final),id}
			case "contradictory notice": query, args = `UPDATE session_message SET data=json_set(data,'$.text',replace(json_extract(data,'$.text'),'</background-result>','PASS</background-result>')) WHERE id=?`, []any{notice}
			case "later continuation", "later invocation before delivery":
				later := mission.Start.Add(time.Second).UnixMilli()
				if change == "later invocation before delivery" { later = mission.Start.Add(255*time.Millisecond).UnixMilli() }
				query, args = `INSERT INTO session_part SELECT message_id,session_id,ordinal+1,type,'later-invocation',?1,?1,json_set(data,'$.id','later-invocation','$.state.status','running','$.time.created',?1,'$.time.completed',0) FROM session_part WHERE call_id=?2`, []any{later,id}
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
			require.Equal(t,notice,audit.Completion)
			require.Equal(t,mission.Start.Add(270*time.Millisecond).UnixMilli(),audit.CompletedAt)
			require.Contains(t,audit.Evidence,notice)
			require.Equal(t,fmt.Sprintf("%x",sha256.Sum256([]byte(body))),audit.ReportHash)
		})
	}
}

func TestNativeReviewPASSBindsAnnotatedReportAndNonblockingExplanation(t *testing.T) {
	const sha="0123456789abcdef0123456789abcdef01234567"
	const generation="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _,harness:=range []string{"opencode","claude","claude-background"} {
		for _,change:=range []string{"legacy","generation note","blocking explanation","actual full shape","wrong generation","missing expected generation","duplicate generation","unknown metadata","wrong repo","wrong SHA","contradictory verdict","listed blocker","prose blocker","hidden blocker","negated prefix then blocker","blocked status","edited report","copied report","wrong role","wrong parent","pending tool","unfinished child","stale continuation"} {
			t.Run(fmt.Sprintf("%s/%s",harness,change),func(t *testing.T) {
				t.Parallel()
				base:=physicalTempDir(t)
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
					case "wrong parent": query=`UPDATE session_v2 SET parent_id='other' WHERE id='child-1'`
					case "pending tool": query,args=`UPDATE session_part SET data=json_set(data,'$.state.status','running') WHERE call_id=?`,[]any{fmt.Sprintf("write-%s",id)}
					case "unfinished child": query,args=`UPDATE session_message SET data=json_remove(data,'$.time.completed') WHERE id=?`,[]any{id}
					case "stale continuation": query,args=`INSERT INTO session_part SELECT message_id,session_id,ordinal+1,type,'later-call',?1,?1,json_set(data,'$.id','later-call','$.state.status','running','$.time.created',?1,'$.time.completed',0) FROM session_part WHERE call_id=?2`,[]any{tests.StartTime.Add(time.Second).UnixMilli(),id}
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

func TestNativeClaudeReviewAcceptsSkillContentStampedBeforeItsToolResult(t *testing.T) {
	// fails when the Skill content row that Claude Code stamps before its tool_result breaks the child chronology (TECH-272)
	const sha = "0123456789abcdef0123456789abcdef01234567"
	cases := map[string]struct {
		metaAt time.Duration
		meta   bool
		valid  bool
	}{
		"skill content after its tool use":  {metaAt: 6 * time.Millisecond, meta: true, valid: true},
		"skill content before its tool use": {metaAt: 4 * time.Millisecond, meta: true},
		"plain row out of order":            {metaAt: 6 * time.Millisecond},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := physicalTempDir(t)
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base: base, Reports: []string{filepath.Join(base, "qa.json"), filepath.Join(base, "old.json")}, Bodies: []string{"QA", "Reviewer"}, Harness: "claude"})
			path := filepath.Join(base, "reviewer.md")
			body := fmt.Sprintf("### Status\ndone\n\n### Verdict\nPASS\n\nrepo at %s\n\n### Summary\nNo open findings.\n### Earlier findings\nnone\n### Blocking\nnone\n### Completion\nAC1 checked.\n### Follow-ups\nnone\n", sha)
			final := fmt.Sprintf("Status: done  \nVerdict: **PASS**  \nReviewed SHA: `%s`  \nReport: `%s`", sha, path)
			fx.Continue(t, tests.NativeMissionData{Role: 1, Report: path, Body: body, Final: final, Start: tests.StartTime})
			at := func(d time.Duration) string { return tests.StartTime.Add(d).Format(time.RFC3339Nano) }
			row := func(fields map[string]any) map[string]any {
				fields["agentId"], fields["sessionId"], fields["isSidechain"] = "child-1", "coordinator", true
				return fields
			}
			skill := []map[string]any{
				row(map[string]any{"type": "assistant", "uuid": "skill-call", "timestamp": at(5 * time.Millisecond), "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "skill-1", "name": "Skill", "input": map[string]any{"skill": "sadensmol-code-review"}}}}}),
				row(map[string]any{"type": "user", "uuid": "skill-result", "timestamp": at(8 * time.Millisecond), "sourceToolAssistantUUID": "skill-call", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "skill-1"}}}}),
				row(map[string]any{"type": "user", "uuid": "skill-content", "timestamp": at(c.metaAt), "isMeta": c.meta, "sourceToolUseID": "skill-1", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Base directory for this skill"}}}}),
			}
			rows := nativeAuditRows(t, fx.Children[1])
			afterPrompt := len(rows) - 3
			rows = append(rows[:afterPrompt], append(skill, rows[afterPrompt:]...)...)
			writeNativeAuditRows(t, fx.Children[1], rows)

			_, err := fx.Activity.VerifyReview(t.Context(), transcript.ReviewData{Run: fx.Run, Report: path, Repo: "repo", SHA: sha, Verdict: "PASS"})

			if !c.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestNativeClaudeAuditsResolveSymlinkedProjectsRootAndRejectInnerSymlinks(t *testing.T) {
	// fails when a symlinked home prefix before ClaudeProjects breaks auditBytes, or when symlinks inside projects bypass it
	cases := map[string]struct {
		relocate func(projects string) string
		wantErr  string
	}{
		"symlinked parent prefix": {},
		"symlinked project directory": {
			relocate: func(projects string) string { return filepath.Join(projects, "project") },
			wantErr:  "without symlinks",
		},
		"symlinked coordinator transcript": {
			relocate: func(projects string) string { return filepath.Join(projects, "project", "coordinator.jsonl") },
			wantErr:  "bounded regular file",
		},
		"symlinked subagents directory": {
			relocate: func(projects string) string { return filepath.Join(projects, "project", "coordinator", "subagents") },
			wantErr:  "without symlinks",
		},
		"symlinked child transcript": {
			relocate: func(projects string) string {
				return filepath.Join(projects, "project", "coordinator", "subagents", "agent-child-0.jsonl")
			},
			wantErr: "bounded regular file",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
			bodies := []string{"QA audit", "Reviewer audit"}
			for i, path := range reports {
				require.NoError(t, os.WriteFile(path, []byte(bodies[i]), 0o600))
			}
			fx := tests.NewNativeAuditFixture(t, tests.NativeAuditFixtureData{Base: base, Reports: reports, Bodies: bodies, Harness: "claude"})

			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			realClaude := filepath.Join(root, "secure", ".claude")
			realProjects := filepath.Join(realClaude, "projects")
			require.NoError(t, os.MkdirAll(realClaude, 0o755))
			require.NoError(t, os.Rename(fx.Activity.ClaudeProjects, realProjects))

			home := filepath.Join(root, "home")
			require.NoError(t, os.MkdirAll(home, 0o755))
			require.NoError(t, os.Symlink(realClaude, filepath.Join(home, ".claude")))

			if tc.relocate != nil {
				target := tc.relocate(realProjects)
				moved := filepath.Join(root, "outside", filepath.Base(target))
				require.NoError(t, os.MkdirAll(filepath.Dir(moved), 0o755))
				require.NoError(t, os.Rename(target, moved))
				require.NoError(t, os.Symlink(moved, target))
			}

			fx.Activity.ClaudeProjects = filepath.Join(home, ".claude", "projects")

			audits, err := fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run: fx.Run, Reports: reports})

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, audits, 2)
		})
	}
}
