package tests

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/transcript"
	"github.com/stretchr/testify/require"
)

func NewProofMigrationAuditFixture(t *testing.T, d NativeAuditFixtureData, kind string) NativeAuditFixture {
	t.Helper()
	if d.Harness != "antigravity" {
		f := NewNativeAuditFixture(t, d)
		for i, body := range d.Bodies {
			old := fmt.Sprintf("fixture-audit equivalent %x", sha256.Sum256([]byte(body)))
			marker := fmt.Sprintf("proof-migration %s %x", kind, sha256.Sum256([]byte(body)))
			if kind == "fixture-marker" {
				continue
			}
			if f.DB != nil {
				_, err := f.DB.Exec(`update session_part set data=replace(data,?1,?2); update session_message set data=replace(data,?1,?2)`, old, marker)
				require.NoError(t, err)
				continue
			}
			for _, path := range []string{f.Parent, f.Children[i]} {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(data), old, marker)), 0o600))
			}
		}
		return f
	}
	const coordinator = "c0ffee00-0000-4000-8000-000000000001"
	brain, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := NativeAuditFixture{
		Activity: transcript.Activity{AntigravityBrain: brain},
		Run: domain.Run{Harness: domain.HarnessAntigravity, AgentSession: coordinator, WorktreeBase: d.Base},
		Parent: filepath.Join(brain, coordinator, ".system_generated", "logs", "transcript_full.jsonl"),
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var parent []map[string]any
	for i, role := range []string{"autopilot-qa", "autopilot-reviewer"} {
		child := fmt.Sprintf("c0ffee00-0000-4000-8000-0000000001%02d", i)
		at := start.Add(time.Duration(i) * time.Minute)
		marker := fmt.Sprintf("proof-migration %s %x", kind, sha256.Sum256([]byte(d.Bodies[i])))
		if kind == "fixture-marker" {
			marker = fmt.Sprintf("fixture-audit equivalent %x", sha256.Sum256([]byte(d.Bodies[i])))
		}
		parent = append(parent,
			map[string]any{"step_index": len(parent), "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": at.Format(time.RFC3339Nano), "tool_calls": []any{map[string]any{"name": "invoke_subagent", "args": map[string]any{"TypeName": role, "Role": "Auditor", "Prompt": "Independently audit the original proof migration."}}}},
			map[string]any{"step_index": len(parent) + 1, "type": "GENERIC", "status": "DONE", "created_at": at.Format(time.RFC3339Nano), "content": fmt.Sprintf("Created the following subagent:\n{\"conversationId\":%q}", child)},
		)
		proofMigrationJSON(t, filepath.Join(brain, coordinator, ".system_generated", "subagents", fmt.Sprintf("%s.json", child)), map[string]any{
			"conversationId": child, "subagentDescriptor": map[string]any{"typeName": role}, "spawnStepIndex": len(parent) - 1,
		})
		rows := []map[string]any{
			{"step_index": 0, "type": "SYSTEM_MESSAGE", "status": "DONE", "created_at": at.Add(time.Second).Format(time.RFC3339Nano), "content": fmt.Sprintf("[Message] timestamp=%s sender=%s priority=MESSAGE_PRIORITY_HIGH content=audit", at.Add(time.Second).Format(time.RFC3339Nano), coordinator)},
			{"step_index": 1, "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": at.Add(2*time.Second).Format(time.RFC3339Nano), "tool_calls": []any{map[string]any{"name": "write_file", "args": map[string]any{"Path": d.Reports[i], "Content": d.Bodies[i]}}}},
			{"step_index": 2, "type": "GENERIC", "status": "DONE", "created_at": at.Add(3*time.Second).Format(time.RFC3339Nano), "content": "Created file."},
			{"step_index": 3, "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": at.Add(4*time.Second).Format(time.RFC3339Nano), "tool_calls": []any{map[string]any{"name": "send_message", "args": map[string]any{"Recipient": coordinator, "Message": marker}}}},
			{"step_index": 4, "type": "GENERIC", "status": "DONE", "created_at": at.Add(5*time.Second).Format(time.RFC3339Nano), "content": "Message sent."},
		}
		childPath := filepath.Join(brain, child, ".system_generated", "logs", "transcript_full.jsonl")
		var lines strings.Builder
		for _, row := range rows {
			data, err := json.Marshal(row)
			require.NoError(t, err)
			lines.Write(data)
			lines.WriteByte('\n')
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(childPath), 0o700))
		require.NoError(t, os.WriteFile(childPath, []byte(lines.String()), 0o600))
		f.Children = append(f.Children, childPath)
		proofMigrationJSON(t, filepath.Join(brain, coordinator, ".system_generated", "messages", fmt.Sprintf("msg-%d.json", i)), map[string]any{
			"id": fmt.Sprintf("msg-%d", i), "recipient": coordinator, "sender": child, "timestamp": at.Add(5500*time.Millisecond).Format(time.RFC3339Nano), "content": marker,
			"sourceMetadata": map[string]any{"tool": map[string]any{"conversationId": child, "stepIndex": 4, "toolCall": map[string]any{"name": "send_message"}}},
		})
	}
	var lines strings.Builder
	for _, row := range parent {
		data, err := json.Marshal(row)
		require.NoError(t, err)
		lines.Write(data)
		lines.WriteByte('\n')
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(f.Parent), 0o700))
	require.NoError(t, os.WriteFile(f.Parent, []byte(lines.String()), 0o600))
	return f
}

func proofMigrationJSON(t *testing.T, path string, value any) {
	t.Helper()
	body, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, body, 0o600))
}

func ContinueProofMigration(t *testing.T, f NativeAuditFixture, d NativeMissionData) {
	t.Helper()
	if f.Run.Harness != domain.HarnessAntigravity {
		f.Continue(t, d)
		return
	}
	require.NoError(t, os.WriteFile(d.Report, []byte(d.Body), 0o600))
	child := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(f.Children[d.Role]))))
	parentBody, err := os.ReadFile(f.Parent)
	require.NoError(t, err)
	step := len(strings.Split(strings.TrimSpace(string(parentBody)), "\n"))
	at := d.Start
	rows := []map[string]any{
		{"step_index": step, "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": at.Format(time.RFC3339Nano), "tool_calls": []any{map[string]any{"name": "send_message", "args": map[string]any{"Recipient": child, "Message": "Continue the independent role mission."}}}},
		{"step_index": step + 1, "type": "GENERIC", "status": "DONE", "created_at": at.Add(time.Millisecond).Format(time.RFC3339Nano), "content": "Message sent."},
	}
	for _, row := range rows {
		body, err := json.Marshal(row)
		require.NoError(t, err)
		parentBody = append(parentBody, append(body, '\n')...)
	}
	require.NoError(t, os.WriteFile(f.Parent, parentBody, 0o600))
	childBody, err := os.ReadFile(f.Children[d.Role])
	require.NoError(t, err)
	childStep := len(strings.Split(strings.TrimSpace(string(childBody)), "\n"))
	rows = []map[string]any{
		{"step_index": childStep, "type": "SYSTEM_MESSAGE", "status": "DONE", "created_at": at.Add(2*time.Millisecond).Format(time.RFC3339Nano), "content": fmt.Sprintf("[Message] timestamp=%s sender=%s priority=MESSAGE_PRIORITY_HIGH content=Continue the independent role mission.", at.Add(2*time.Millisecond).Format(time.RFC3339Nano), f.Run.AgentSession)},
		{"step_index": childStep + 1, "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": at.Add(3*time.Millisecond).Format(time.RFC3339Nano), "tool_calls": []any{map[string]any{"name": "write_file", "args": map[string]any{"Path": d.Report, "Content": d.Body}}}},
		{"step_index": childStep + 2, "type": "GENERIC", "status": "DONE", "created_at": at.Add(4*time.Millisecond).Format(time.RFC3339Nano), "content": "Created file."},
		{"step_index": childStep + 3, "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": at.Add(5*time.Millisecond).Format(time.RFC3339Nano), "tool_calls": []any{map[string]any{"name": "send_message", "args": map[string]any{"Recipient": f.Run.AgentSession, "Message": d.Final}}}},
		{"step_index": childStep + 4, "type": "GENERIC", "status": "DONE", "created_at": at.Add(6*time.Millisecond).Format(time.RFC3339Nano), "content": "Message sent."},
	}
	for _, row := range rows {
		body, err := json.Marshal(row)
		require.NoError(t, err)
		childBody = append(childBody, append(body, '\n')...)
	}
	require.NoError(t, os.WriteFile(f.Children[d.Role], childBody, 0o600))
	proofMigrationJSON(t, filepath.Join(f.Activity.AntigravityBrain, f.Run.AgentSession, ".system_generated", "messages", fmt.Sprintf("msg-%d-%d.json", d.Role, at.UnixMilli())), map[string]any{
		"id": fmt.Sprintf("msg-%d-%d", d.Role, at.UnixMilli()), "recipient": f.Run.AgentSession, "sender": child,
		"timestamp": at.Add(7*time.Millisecond).Format(time.RFC3339Nano), "content": d.Final,
		"sourceMetadata": map[string]any{"tool": map[string]any{"conversationId": child, "stepIndex": childStep + 4, "toolCall": map[string]any{"name": "send_message"}}},
	})
}
