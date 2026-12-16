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
	f := NativeAuditFixture{Run: domain.Run{WorktreeBase: d.Base}}
	roles := []string{"autopilot-qa", "autopilot-reviewer"}
	if d.Harness == "opencode" {
		f.Activity.OpenCodeDB = NewOpenCodeV2Store(t)
		db, err := sql.Open("sqlite", f.Activity.OpenCodeDB)
		require.NoError(t, err)
		f.DB = db
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		AddOpenCodeV2Session(t, db, OpenCodeV2Session{ID:"coordinator", Directory:d.Base, Agent:"main", Created:1})
		AddOpenCodeV2Message(t, db, OpenCodeV2Message{ID:"parent-message", Session:"coordinator", Type:"assistant", Created:9, Data:map[string]any{"agent":"main", "finish":"tool-calls", "time":map[string]any{"created":9, "completed":51}}})
		for i, role := range roles {
			child := fmt.Sprintf("child-%d", i)
			AddOpenCodeV2Session(t, db, OpenCodeV2Session{ID:child, Parent:"coordinator", Directory:d.Base, Agent:role, Created:11})
			addOpenCodeMission(t, db, openCodeMissionData{Key:fmt.Sprintf("%d", i), Call:fmt.Sprintf("call-%d", i), Final:fmt.Sprintf("final-%d", i), Launch:"parent-message", Ordinal:i, Role:role, Child:child, Report:d.Reports[i], Body:d.Bodies[i], Verdict:fmt.Sprintf("fixture-audit equivalent %x", sha256.Sum256([]byte(d.Bodies[i]))), Start:10})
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
	require.NoError(t, os.WriteFile(d.Report, []byte(d.Body), 0o600))
	role := []string{"autopilot-qa", "autopilot-reviewer"}[d.Role]
	child := fmt.Sprintf("child-%d", d.Role)
	id := fmt.Sprintf("continuation-%d-%d", d.Role, d.Start.UnixMilli())
	if f.DB != nil {
		start := d.Start.UnixMilli()
		launch := fmt.Sprintf("invoke-%s", id)
		AddOpenCodeV2Message(t, f.DB, OpenCodeV2Message{ID:launch, Session:"coordinator", Type:"assistant", Created:start-1, Data:map[string]any{"agent":"main", "finish":"tool-calls", "time":map[string]any{"created":start-1, "completed":start+41}}})
		addOpenCodeMission(t, f.DB, openCodeMissionData{Key:id, Call:id, Final:id, Launch:launch, Role:role, Child:child, Resume:true, Report:d.Report, Body:d.Body, Verdict:d.Final, Start:start})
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

type openCodeMissionData struct {
	Key string
	Call string
	Final string
	Launch string
	Ordinal int
	Role string
	Child string
	Resume bool
	Report string
	Body string
	Verdict string
	Start int64
}

// addOpenCodeMission stores one role mission as OpenCode 2 records it: the coordinator's subagent call in its launch
// message, the child's turn that writes the report and ends with the verdict, the child's idle record and the
// coordinator's subagent notice. A resumed mission continues the child by its session id.
func addOpenCodeMission(t *testing.T, db *sql.DB, d openCodeMissionData) {
	t.Helper()
	const description = "Independent fixture role mission"
	input := map[string]any{"agent":d.Role, "description":description, "prompt":"Complete the independent role mission."}
	if d.Resume {
		input["sessionID"] = d.Child
	}
	AddOpenCodeV2Part(t, db, OpenCodeV2Part{Message:d.Launch, Session:"coordinator", Ordinal:d.Ordinal, Created:d.Start, Updated:d.Start+40, Data:OpenCodeV2Tool(OpenCodeV2ToolData{ID:d.Call, Name:"subagent", Status:"completed", Input:input, Metadata:map[string]any{"sessionID":d.Child, "status":"running", "truncated":false}, Created:d.Start, Completed:d.Start+40})})
	AddOpenCodeV2Message(t, db, OpenCodeV2Message{ID:fmt.Sprintf("prompt-%s", d.Key), Session:d.Child, Type:"user", Created:d.Start+100, Data:map[string]any{"text":"Complete the independent role mission."}})
	writer := fmt.Sprintf("write-message-%s", d.Key)
	AddOpenCodeV2Message(t, db, OpenCodeV2Message{ID:writer, Session:d.Child, Type:"assistant", Created:d.Start+150, Data:map[string]any{"agent":d.Role, "finish":"tool-calls", "time":map[string]any{"created":d.Start+150, "completed":d.Start+215}}})
	AddOpenCodeV2Part(t, db, OpenCodeV2Part{Message:writer, Session:d.Child, Created:d.Start+200, Updated:d.Start+210, Data:OpenCodeV2Tool(OpenCodeV2ToolData{ID:fmt.Sprintf("write-%s", d.Key), Name:"write", Status:"completed", Input:map[string]any{"path":d.Report, "content":d.Body}, Created:d.Start+200, Completed:d.Start+210})})
	AddOpenCodeV2Message(t, db, OpenCodeV2Message{ID:d.Final, Session:d.Child, Type:"assistant", Created:d.Start+220, Data:map[string]any{"agent":d.Role, "finish":"stop", "time":map[string]any{"created":d.Start+220, "completed":d.Start+250}}})
	AddOpenCodeV2Part(t, db, OpenCodeV2Part{Message:d.Final, Session:d.Child, Created:d.Start+250, Data:map[string]any{"type":"text", "text":d.Verdict}})
	AddOpenCodeV2Message(t, db, OpenCodeV2Message{ID:fmt.Sprintf("idle-%s", d.Key), Session:d.Child, Type:"idle", Created:d.Start+255, Data:map[string]any{"outcome":"succeeded"}})
	notice := fmt.Sprintf("<background-result kind=\"subagent\" sessionID=\"%s\" state=\"completed\" description=\"%s\">\n%s\n</background-result>", d.Child, description, d.Verdict)
	AddOpenCodeV2Message(t, db, OpenCodeV2Message{ID:fmt.Sprintf("notice-%s", d.Key), Session:"coordinator", Type:"synthetic", Created:d.Start+270, Data:map[string]any{"metadata":map[string]any{"source":"subagent", "childID":d.Child, "agent":"Autopilot role", "state":"completed"}, "text":notice, "description":description}})
}
