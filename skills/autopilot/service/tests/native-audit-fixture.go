package tests

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/transcript"
)

type NativeAuditFixture struct {
	Background bool
	Activity transcript.Activity
	Run domain.Run
	DB *sql.DB
	Parent string
	Children []string
}

type NativeAuditFixtureData struct {
	Base string
	Reports []string
	Bodies []string
	Harness string
}

func NewNativeAuditFixture(t *testing.T, d NativeAuditFixtureData) NativeAuditFixture {
	t.Helper()
	root := t.TempDir()
	f := NativeAuditFixture{Run: domain.Run{WorktreeBase: d.Base}, Background:d.Harness=="opencode-background"}
	roles := []string{"autopilot-qa", "autopilot-reviewer"}
	if d.Harness == "opencode" || d.Harness == "opencode-background" {
		f.Activity.OpenCodeDB = filepath.Join(root, "native.db")
		db, err := sql.Open("sqlite", f.Activity.OpenCodeDB)
		require.NoError(t, err)
		f.DB = db
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		_, err = db.Exec(`create table session(id text primary key, directory text, parent_id text, agent text, time_archived integer, time_created integer);
			create table message(id text primary key, session_id text, time_created integer, data text);
			create table part(id text primary key, message_id text, session_id text, time_created integer, data text);`)
		require.NoError(t, err)
		_, err = db.Exec(`insert into session values ('coordinator', ?, null, 'main', null, 1)`, d.Base)
		require.NoError(t, err)
		_, err = db.Exec(`insert into message values ('parent-message','coordinator',1,'{"role":"assistant","agent":"main","finish":"tool-calls","time":{"created":1,"completed":41}}')`)
		require.NoError(t, err)
		for i, role := range roles {
			hash := fmt.Sprintf("%x", sha256.Sum256([]byte(d.Bodies[i])))
			marker := fmt.Sprintf("fixture-audit equivalent %s", hash)
			child := fmt.Sprintf("child-%d", i)
			_, err = db.Exec(`insert into session values (?, ?, 'coordinator', ?, null, 2)`, child, d.Base, role)
			require.NoError(t, err)
			call := fmt.Sprintf(`{"type":"tool","tool":"task","state":{"status":"completed","input":{"subagent_type":%q},"metadata":{"parentSessionId":"coordinator","sessionId":%q},"output":%q,"time":{"start":10,"end":40}}}`, role, child, fmt.Sprintf("<task id=\"%s\" state=\"completed\">\n<task_result>%s</task_result>\n</task>", child, marker))
			_, err = db.Exec(`insert into part values (?, 'parent-message', 'coordinator', 2, ?)`, fmt.Sprintf("call-%d", i), call)
			require.NoError(t, err)
			message := fmt.Sprintf(`{"role":"assistant","agent":%q,"finish":"stop","time":{"completed":30}}`, role)
			_, err = db.Exec(`insert into message values (?, ?, 30, ?)`, fmt.Sprintf("final-%d", i), child, message)
			require.NoError(t, err)
			write := fmt.Sprintf(`{"type":"tool","tool":"write","state":{"status":"completed","input":{"filePath":%q,"content":%q},"time":{"start":20,"end":25}}}`, d.Reports[i], d.Bodies[i])
			_, err = db.Exec(`insert into part values (?, 'write-message', ?, 20, ?)`, fmt.Sprintf("write-%d", i), child, write)
			require.NoError(t, err)
			_, err = db.Exec(`insert into part values (?, ?, ?, 30, ?)`, fmt.Sprintf("text-%d", i), fmt.Sprintf("final-%d", i), child, fmt.Sprintf(`{"type":"text","text":%q}`, marker))
			require.NoError(t, err)
		}
		return f
	}
	f.Activity.ClaudeProjects = root
	f.Run.AgentSession = "coordinator"
	f.Parent = filepath.Join(root, "project", "coordinator.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(f.Parent), 0o700))
	var parent []byte
	for i, role := range roles {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(d.Bodies[i])))
		marker := fmt.Sprintf("fixture-audit equivalent %s", hash)
		child := fmt.Sprintf("child-%d", i)
		parent = append(parent, []byte(fmt.Sprintf("{\"type\":\"assistant\",\"uuid\":\"invoke-%d\",\"timestamp\":\"2026-01-01T00:00:00.010Z\",\"sessionId\":\"coordinator\",\"message\":{\"content\":[{\"type\":\"tool_use\",\"id\":\"call-%d\",\"name\":\"Agent\",\"input\":{\"subagent_type\":%q}}]}}\n", i, i, role))...)
		parent = append(parent, []byte(fmt.Sprintf("{\"type\":\"user\",\"uuid\":\"complete-%d\",\"timestamp\":\"2026-01-01T00:00:00.040Z\",\"sourceToolAssistantUUID\":\"invoke-%d\",\"sessionId\":\"coordinator\",\"message\":{\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"call-%d\"}]},\"toolUseResult\":{\"status\":\"completed\",\"agentId\":%q,\"agentType\":%q,\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", i, i, i, child, role, marker))...)
		if d.Harness == "claude-background" {
			lines := bytes.Split(bytes.TrimSuffix(parent, []byte{'\n'}), []byte{'\n'})
			var launch map[string]any
			require.NoError(t, json.Unmarshal(lines[len(lines)-1], &launch))
			launch["toolUseResult"] = map[string]any{"status":"async_launched", "agentId":child, "prompt":"Original role mission"}
			launch["timestamp"] = "2026-01-01T00:00:00.012Z"
			encoded, err := json.Marshal(launch)
			require.NoError(t, err)
			lines[len(lines)-1] = encoded
			parent = append(bytes.Join(lines, []byte{'\n'}), '\n')
			notice := fmt.Sprintf("<task-notification>\n<task-id>%s</task-id>\n<tool-use-id>call-%d</tool-use-id>\n<status>completed</status>\n<note>A task-notification fires each time this agent stops with no live background children of its own. The user can send it another message and resume it, so the same task-id may notify more than once.</note>\n<result>%s</result>\n</task-notification>", child, i, marker)
			row := map[string]any{"type":"user", "uuid":fmt.Sprintf("notice-%d",i), "timestamp":"2026-01-01T00:00:00.040Z", "sessionId":"coordinator", "origin":map[string]any{"kind":"task-notification", "producer":"session-task"}, "message":map[string]any{"content":[]any{map[string]any{"type":"text", "text":notice}}}}
			encoded, err = json.Marshal(row)
			require.NoError(t, err)
			parent = append(parent, append(encoded, '\n')...)
		}
		childPath := filepath.Join(root, "project", "coordinator", "subagents", fmt.Sprintf("agent-%s.jsonl", child))
		require.NoError(t, os.MkdirAll(filepath.Dir(childPath), 0o700))
		rows := []map[string]any{
			{"type":"user", "uuid":"audit-prompt", "timestamp":"2026-01-01T00:00:00.011Z", "agentId":child, "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":"Independently audit the pinned fixture revisions."}},
			{"type":"assistant", "uuid":"audit-write", "parentUuid":"audit-prompt", "timestamp":"2026-01-01T00:00:00.020Z", "agentId":child, "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":[]any{map[string]any{"type":"tool_use", "id":"report-write", "name":"Write", "input":map[string]any{"file_path":d.Reports[i], "content":d.Bodies[i]}}}}},
			{"type":"user", "uuid":"audit-write-result", "parentUuid":"audit-write", "sourceToolAssistantUUID":"audit-write", "timestamp":"2026-01-01T00:00:00.025Z", "agentId":child, "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":[]any{map[string]any{"type":"tool_result", "tool_use_id":"report-write"}}}},
			{"type":"assistant", "uuid":"audit-verdict", "parentUuid":"audit-write-result", "timestamp":"2026-01-01T00:00:00.030Z", "agentId":child, "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"stop_reason":"end_turn", "content":[]any{map[string]any{"type":"text", "text":marker}}}},
		}
		var content []byte
		for _, row := range rows {
			body, err := json.Marshal(row)
			require.NoError(t, err)
			content = append(content, append(body, '\n')...)
		}
		require.NoError(t, os.WriteFile(childPath, content, 0o600))
		f.Children = append(f.Children, childPath)
	}
	require.NoError(t, os.WriteFile(f.Parent, parent, 0o600))
	return f
}

type NativeMissionData struct {
	Role int
	Report string
	Body string
	Final string
	Start time.Time
	Background bool
}

func (f NativeAuditFixture) Continue(t *testing.T, d NativeMissionData) {
	t.Helper()
	d.Background = d.Background || f.Background
	require.NoError(t, os.WriteFile(d.Report, []byte(d.Body), 0o600))
	role := []string{"autopilot-qa", "autopilot-reviewer"}[d.Role]
	child := fmt.Sprintf("child-%d", d.Role)
	id := fmt.Sprintf("continuation-%d-%d", d.Role, d.Start.UnixMilli())
	if f.DB != nil {
		description := "Independent fixture role mission"
		input := map[string]any{"subagent_type":role, "task_id":child, "description":description}
		metadata := map[string]any{"parentSessionId":"coordinator", "sessionId":child}
		output := fmt.Sprintf("<task id=\"%s\" state=\"completed\">\n<task_result>%s</task_result>\n</task>", child, d.Final)
		writeStart, writeEnd, completed := 20*time.Millisecond, 25*time.Millisecond, 30*time.Millisecond
		if d.Background {
			input["background"], metadata["background"], metadata["jobId"] = true, true, child
			output = fmt.Sprintf("<task id=\"%s\" state=\"running\">\n<summary>Background task started: %s</summary>\n<task_result>Continue other work; completion will arrive later.</task_result>\n</task>", child, description)
			writeStart, writeEnd, completed = 200*time.Millisecond, 210*time.Millisecond, 250*time.Millisecond
		}
		call := map[string]any{"type":"tool", "tool":"task", "state":map[string]any{"status":"completed", "input":input, "metadata":metadata, "output":output, "time":map[string]any{"start":d.Start.UnixMilli(), "end":d.Start.Add(40*time.Millisecond).UnixMilli()}}}
		body, err := json.Marshal(call)
		require.NoError(t, err)
		_, err = f.DB.Exec(`INSERT INTO part VALUES (?, ?, 'coordinator', ?, ?)`, id, fmt.Sprintf("invoke-%s", id), d.Start.UnixMilli(), string(body))
		require.NoError(t, err)
		body, err = json.Marshal(map[string]any{"role":"assistant", "agent":"main", "finish":"tool-calls", "time":map[string]any{"created":d.Start.Add(-time.Millisecond).UnixMilli(), "completed":d.Start.Add(41*time.Millisecond).UnixMilli()}})
		require.NoError(t, err)
		_, err = f.DB.Exec(`INSERT INTO message VALUES (?, 'coordinator', ?, ?)`, fmt.Sprintf("invoke-%s", id), d.Start.Add(-time.Millisecond).UnixMilli(), string(body))
		require.NoError(t, err)
		body, err = json.Marshal(map[string]any{"role":"assistant", "agent":role, "finish":"stop", "time":map[string]any{"completed":d.Start.Add(completed).UnixMilli()}})
		require.NoError(t, err)
		_, err = f.DB.Exec(`INSERT INTO message VALUES (?, ?, ?, ?)`, id, child, d.Start.Add(completed).UnixMilli(), string(body))
		require.NoError(t, err)
		body, err = json.Marshal(map[string]any{"type":"tool", "tool":"write", "state":map[string]any{"status":"completed", "input":map[string]any{"filePath":d.Report, "content":d.Body}, "time":map[string]any{"start":d.Start.Add(writeStart).UnixMilli(), "end":d.Start.Add(writeEnd).UnixMilli()}}})
		require.NoError(t, err)
		_, err = f.DB.Exec(`INSERT INTO part VALUES (?, ?, ?, ?, ?)`, fmt.Sprintf("write-%s", id), id, child, d.Start.Add(writeStart).UnixMilli(), string(body))
		require.NoError(t, err)
		body, err = json.Marshal(map[string]any{"type":"text", "text":d.Final})
		require.NoError(t, err)
		_, err = f.DB.Exec(`INSERT INTO part VALUES (?, ?, ?, ?, ?)`, fmt.Sprintf("text-%s", id), id, child, d.Start.Add(completed).UnixMilli(), string(body))
		require.NoError(t, err)
		if d.Background {
			body, err = json.Marshal(map[string]any{"role":"user", "agent":"main", "time":map[string]any{"created":d.Start.Add(260*time.Millisecond).UnixMilli()}})
			require.NoError(t, err)
			_, err = f.DB.Exec(`INSERT INTO message VALUES (?, 'coordinator', ?, ?)`, fmt.Sprintf("notice-%s", id), d.Start.Add(260*time.Millisecond).UnixMilli(), string(body))
			require.NoError(t, err)
			body, err = json.Marshal(map[string]any{"type":"text", "synthetic":true, "text":fmt.Sprintf("<task id=\"%s\" state=\"completed\">\n<summary>Background task completed: %s</summary>\n<task_result>\n%s\n</task_result>\n</task>", child, description, d.Final)})
			require.NoError(t, err)
			_, err = f.DB.Exec(`INSERT INTO part VALUES (?, ?, 'coordinator', ?, ?)`, fmt.Sprintf("notice-part-%s", id), fmt.Sprintf("notice-%s", id), d.Start.Add(270*time.Millisecond).UnixMilli(), string(body))
			require.NoError(t, err)
		}
		return
	}
	parent, err := os.ReadFile(f.Parent)
	require.NoError(t, err)
	tool, input := "Agent", map[string]any{"subagent_type":role, "resume":child}
	result := map[string]any{"status":"completed", "agentId":child, "agentType":role, "content":[]any{map[string]any{"type":"text", "text":d.Final}}}
	if d.Background { tool, input, result = "SendMessage", map[string]any{"to":child, "message":"Continue the full role mission."}, map[string]any{"success":true} }
	rows := []map[string]any{
		{"type":"assistant", "uuid":id, "timestamp":d.Start.Format(time.RFC3339Nano), "sessionId":"coordinator", "message":map[string]any{"content":[]any{map[string]any{"type":"tool_use", "id":id, "name":tool, "input":input}}}},
		{"type":"user", "uuid":fmt.Sprintf("reply-%s", id), "timestamp":d.Start.Add(40*time.Millisecond).Format(time.RFC3339Nano), "sourceToolAssistantUUID":id, "sessionId":"coordinator", "message":map[string]any{"content":[]any{map[string]any{"type":"tool_result", "tool_use_id":id}}}, "toolUseResult":result},
	}
	if d.Background {
		rows[1]["timestamp"] = d.Start.Add(time.Millisecond).Format(time.RFC3339Nano)
		notice := fmt.Sprintf("<task-notification><task-id>%s</task-id><tool-use-id>call-%d</tool-use-id><status>completed</status><note>A task-notification fires each time this agent stops with no live background children of its own. The user can send it another message and resume it, so the same task-id may notify more than once.</note><result>%s</result></task-notification>", child, d.Role, d.Final)
		rows = append(rows, map[string]any{"type":"user", "uuid":fmt.Sprintf("notice-%s", id), "timestamp":d.Start.Add(40*time.Millisecond).Format(time.RFC3339Nano), "sessionId":"coordinator", "origin":map[string]any{"kind":"task-notification", "producer":"session-task"}, "message":map[string]any{"content":notice}})
	}
	for _, row := range rows {
		body, err := json.Marshal(row)
		require.NoError(t, err)
		parent = append(parent, append(body, '\n')...)
	}
	require.NoError(t, os.WriteFile(f.Parent, parent, 0o600))
	childPath := f.Children[d.Role]
	body, err := os.ReadFile(childPath)
	require.NoError(t, err)
	rows = []map[string]any{
		{"type":"user", "uuid":fmt.Sprintf("prompt-%s", id), "timestamp":d.Start.Add(2*time.Millisecond).Format(time.RFC3339Nano), "agentId":child, "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":"Complete the independent role mission."}},
		{"type":"assistant", "uuid":fmt.Sprintf("write-%s", id), "timestamp":d.Start.Add(20*time.Millisecond).Format(time.RFC3339Nano), "agentId":child, "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":[]any{map[string]any{"type":"tool_use", "id":id, "name":"Write", "input":map[string]any{"file_path":d.Report, "content":d.Body}}}}},
		{"type":"user", "uuid":fmt.Sprintf("result-%s", id), "timestamp":d.Start.Add(25*time.Millisecond).Format(time.RFC3339Nano), "sourceToolAssistantUUID":fmt.Sprintf("write-%s", id), "agentId":child, "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"content":[]any{map[string]any{"type":"tool_result", "tool_use_id":id}}}},
		{"type":"assistant", "uuid":fmt.Sprintf("final-%s", id), "timestamp":d.Start.Add(30*time.Millisecond).Format(time.RFC3339Nano), "agentId":child, "sessionId":"coordinator", "isSidechain":true, "message":map[string]any{"stop_reason":"end_turn", "content":[]any{map[string]any{"type":"text", "text":d.Final}}}},
	}
	for _, row := range rows {
		encoded, err := json.Marshal(row)
		require.NoError(t, err)
		body = append(body, append(encoded, '\n')...)
	}
	require.NoError(t, os.WriteFile(childPath, body, 0o600))
}
