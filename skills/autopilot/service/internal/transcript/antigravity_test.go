package transcript_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/transcript"
)

const (
	agyCoordinator = "c0ffee00-0000-4000-8000-000000000001"
	agyBuilder     = "c0ffee00-0000-4000-8000-000000000002"
)

// agyFixture copies the agy brain of testdata, a coordinator with a builder that runs a build, into a new folder.
func agyFixture(t *testing.T) string {
	t.Helper()
	brain := t.TempDir()
	src := filepath.Join("testdata", "antigravity", "brain")
	require.NoError(t, filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(brain, rel)), 0o755))
		return os.WriteFile(filepath.Join(brain, rel), data, 0o644)
	}))
	return brain
}

func appendAgyStep(t *testing.T, brain, conversation, step string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(brain, conversation, ".system_generated", "logs", "transcript_full.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = fmt.Fprintln(f, step)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestAntigravityTokens(t *testing.T) {
	brain := agyFixture(t)
	cases := map[string]struct {
		conversation string
		want         int
	}{
		"newest model call of the coordinator": {conversation: agyCoordinator, want: 33000},
		"subagent conversation":                {conversation: agyBuilder, want: 1100},
		"no transcript":                        {conversation: "gone"},
		"no conversation":                      {},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := transcript.AntigravityTokens(brain, c.conversation)

			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}

func TestActivity_AntigravityReadsTheCoordinatorAndItsSubagents(t *testing.T) {
	cases := map[string]struct {
		finished bool
		want     transcript.Progress
	}{
		"subagent build that runs": {want: transcript.Progress{At: time.Date(2026, 12, 17, 10, 0, 30, 0, time.UTC), Busy: true}},
		// the coordinator's inbox waiter still runs in the background, and is no work
		"subagent build that ended": {finished: true, want: transcript.Progress{At: time.Date(2026, 12, 17, 10, 0, 38, 0, time.UTC)}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			brain := agyFixture(t)
			if c.finished {
				appendAgyStep(t, brain, agyBuilder, `{"step_index":4,"type":"GENERIC","status":"DONE","created_at":"2026-12-17T10:00:31Z","content":"Created At: 2026-12-17T14:00:31+04:00\nCompleted At: 2026-12-17T14:00:38+04:00\nCommand exited with code 0."}`)
			}
			activity := transcript.Activity{AntigravityBrain: brain}

			got, err := activity.RunProgress(t.Context(), domain.Run{Harness: domain.HarnessAntigravity, AgentSession: agyCoordinator})

			require.NoError(t, err)
			require.True(t, c.want.At.Equal(got.At), "want %s, got %s", c.want.At, got.At)
			require.Equal(t, c.want.Busy, got.Busy)
		})
	}
}

func TestActivity_AntigravityTakesTheConversationFromTheSessionFile(t *testing.T) {
	brain := agyFixture(t)
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "run"), 0o755))
	require.NoError(t, os.WriteFile(domain.AntigravitySessionPath(base), []byte(agyCoordinator+"\n"), 0o644))
	activity := transcript.Activity{AntigravityBrain: brain}

	got, err := activity.RunProgress(t.Context(), domain.Run{Harness: domain.HarnessAntigravity, WorktreeBase: base})

	require.NoError(t, err)
	require.True(t, got.Busy)
}

func TestActivity_AntigravityRunBeforeItsConversationHasNoProgress(t *testing.T) {
	activity := transcript.Activity{AntigravityBrain: t.TempDir()}

	got, err := activity.RunProgress(t.Context(), domain.Run{Harness: domain.HarnessAntigravity, WorktreeBase: t.TempDir()})

	require.NoError(t, err)
	require.Equal(t, transcript.Progress{}, got)
}

func TestReadAntigravitySessionFile(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]struct {
		content string
		missing bool
		want    string
		err     string
	}{
		"conversation id":    {content: agyCoordinator + "\n", want: agyCoordinator},
		"missing file":       {missing: true},
		"not a conversation": {content: "../../etc/passwd", err: "holds no conversation id"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
			if !c.missing {
				require.NoError(t, os.WriteFile(path, []byte(c.content), 0o644))
			}

			got, err := transcript.ReadAntigravitySessionFile(path)

			if c.err != "" {
				require.ErrorContains(t, err, c.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}

// agyAudit is an agy coordinator whose QA and reviewer children each wrote their report and sent the verdict back.
type agyAudit struct {
	brain, base string
	reports     []string
	steps       []string
	children    map[string][]string
}

const agyAuditStart = "2026-12-17T11:00:00Z"

func newAgyAudit(t *testing.T) *agyAudit {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	brain, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	a := &agyAudit{brain: brain, base: base, children: map[string][]string{}}
	for i, role := range []string{"autopilot-qa", "autopilot-reviewer"} {
		report := filepath.Join(base, "run", fmt.Sprintf("%s.md", role))
		require.NoError(t, os.MkdirAll(filepath.Dir(report), 0o755))
		body := fmt.Sprintf("# %s audit\n", role)
		require.NoError(t, os.WriteFile(report, []byte(body), 0o644))
		a.reports = append(a.reports, report)
		child := fmt.Sprintf("c0ffee00-0000-4000-8000-0000000001%02d", i)
		launch := len(a.steps)
		a.steps = append(a.steps,
			agyStepLine(t, launch, "PLANNER_RESPONSE", "DONE", agyAuditStart, "", []map[string]any{{"name": "invoke_subagent", "args": map[string]any{"TypeName": role, "Role": "Auditor", "Prompt": "audit"}}}),
			agyStepLine(t, launch+1, "GENERIC", "DONE", agyAuditStart, fmt.Sprintf("Created the following subagent:\n{\n  \"conversationId\":  %q\n}", child), nil),
		)
		writeJSON(t, filepath.Join(brain, agyCoordinator, ".system_generated", "subagents", child+".json"),
			map[string]any{"conversationId": child, "subagentDescriptor": map[string]any{"typeName": role}, "spawnStepIndex": launch + 1})
		verdict := fmt.Sprintf("fixture-audit equivalent %x", sha256.Sum256([]byte(body)))
		a.children[child] = []string{
			agyStepLine(t, 0, "SYSTEM_MESSAGE", "DONE", "2026-12-17T11:00:01Z", fmt.Sprintf("[Message] timestamp=2026-12-17T11:00:01Z sender=%s priority=MESSAGE_PRIORITY_HIGH content=audit", agyCoordinator), nil),
			agyStepLine(t, 1, "PLANNER_RESPONSE", "DONE", "2026-12-17T11:00:02Z", "", []map[string]any{{"name": "write_file", "args": map[string]any{"Path": report, "Content": body}}}),
			agyStepLine(t, 2, "GENERIC", "DONE", "2026-12-17T11:00:03Z", "Created file.", nil),
			agyStepLine(t, 3, "PLANNER_RESPONSE", "DONE", "2026-12-17T11:00:04Z", "", []map[string]any{{"name": "send_message", "args": map[string]any{"Recipient": agyCoordinator, "Message": verdict}}}),
			agyStepLine(t, 4, "GENERIC", "DONE", "2026-12-17T11:00:05Z", "Message sent.", nil),
		}
		writeJSON(t, filepath.Join(brain, agyCoordinator, ".system_generated", "messages", fmt.Sprintf("msg-%d.json", i)), map[string]any{
			"id": fmt.Sprintf("msg-%d", i), "recipient": agyCoordinator, "sender": child, "timestamp": "2026-12-17T11:00:05.5Z", "content": verdict,
			"sourceMetadata": map[string]any{"tool": map[string]any{"conversationId": child, "stepIndex": 4, "toolCall": map[string]any{"name": "send_message"}}},
		})
	}
	return a
}

func agyStepLine(t *testing.T, index int, kind, status, at, content string, calls []map[string]any) string {
	t.Helper()
	step := map[string]any{"step_index": index, "type": kind, "status": status, "created_at": at}
	if content != "" {
		step["content"] = content
	}
	if calls != nil {
		step["tool_calls"] = calls
	}
	data, err := json.Marshal(step)
	require.NoError(t, err)
	return string(data)
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

func (a *agyAudit) write(t *testing.T) {
	t.Helper()
	for conversation, steps := range map[string][]string{agyCoordinator: a.steps} {
		writeLines(t, filepath.Join(a.brain, conversation, ".system_generated", "logs", "transcript_full.jsonl"), steps)
	}
	for child, steps := range a.children {
		writeLines(t, filepath.Join(a.brain, child, ".system_generated", "logs", "transcript_full.jsonl"), steps)
	}
}

func writeLines(t *testing.T, path string, lines []string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
}

func (a *agyAudit) verify(t *testing.T) ([]domain.NativeAudit, error) {
	t.Helper()
	a.write(t)
	activity := transcript.Activity{AntigravityBrain: a.brain}
	run := domain.Run{Harness: domain.HarnessAntigravity, AgentSession: agyCoordinator, WorktreeBase: a.base}
	return activity.VerifyAudits(t.Context(), transcript.AuditData{Run: run, Reports: a.reports})
}

func TestNativeAntigravityAuditsBindTheReportWriteAndTheVerdictMessage(t *testing.T) {
	a := newAgyAudit(t)

	audits, err := a.verify(t)

	require.NoError(t, err)
	require.Len(t, audits, 2)
	for i, audit := range audits {
		require.Equal(t, domain.HarnessAntigravity, audit.Harness)
		require.Equal(t, agyCoordinator, audit.Coordinator)
		require.Equal(t, a.reports[i], audit.Report)
		require.Equal(t, fmt.Sprintf("msg-%d", i), audit.Completion)
		require.Equal(t, fmt.Sprintf("%s:1:0", audit.Child), audit.Write)
	}
	require.NotEqual(t, audits[0].Child, audits[1].Child)
}

func TestNativeAntigravityAuditsRejectAnIncompleteMission(t *testing.T) {
	qa := "c0ffee00-0000-4000-8000-000000000100"
	cases := map[string]func(t *testing.T, a *agyAudit){
		"report written with other content": func(t *testing.T, a *agyAudit) {
			a.children[qa][1] = strings.Replace(a.children[qa][1], `"Content":"# autopilot-qa audit\n"`, `"Content":"forged"`, 1)
		},
		"report edited after its write": func(t *testing.T, a *agyAudit) {
			edit := agyStepLine(t, 3, "PLANNER_RESPONSE", "DONE", "2026-12-17T11:00:03Z", "", []map[string]any{{"name": "edit_file", "args": map[string]any{"Path": a.reports[0], "Target": "a", "Replacement": "b"}}})
			result := agyStepLine(t, 4, "GENERIC", "DONE", "2026-12-17T11:00:03Z", "Made 1 replacement.", nil)
			a.children[qa] = append(a.children[qa][:3], append([]string{edit, result}, a.children[qa][3:]...)...)
		},
		"verdict never reached the coordinator": func(t *testing.T, a *agyAudit) {
			require.NoError(t, os.Remove(filepath.Join(a.brain, agyCoordinator, ".system_generated", "messages", "msg-0.json")))
		},
		// fails when inbox sourceMetadata.tool.stepIndex matches the planner call step instead of the GENERIC tool result step
		"verdict notice cites planner step instead of tool result step": func(t *testing.T, a *agyAudit) {
			path := filepath.Join(a.brain, agyCoordinator, ".system_generated", "messages", "msg-0.json")
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(data), `"stepIndex":4`, `"stepIndex":3`, 1)), 0o644))
		},
		"work after the verdict": func(t *testing.T, a *agyAudit) {
			a.children[qa] = append(a.children[qa],
				agyStepLine(t, 5, "PLANNER_RESPONSE", "DONE", "2026-12-17T11:00:06Z", "", []map[string]any{{"name": "run_command", "args": map[string]any{"CommandLine": "rm -rf ."}}}))
		},
		"child launched under another role": func(t *testing.T, a *agyAudit) {
			a.steps[0] = strings.Replace(a.steps[0], `"TypeName":"autopilot-qa"`, `"TypeName":"autopilot-builder"`, 1)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			a := newAgyAudit(t)
			change(t, a)

			_, err := a.verify(t)

			require.Error(t, err)
		})
	}
}

func TestNativeAntigravityAuditsResolveSymlinkedBrainRootAndRejectInnerSymlinks(t *testing.T) {
	// fails when a symlinked home prefix before AntigravityBrain breaks auditBytes, or when symlinks inside brain bypass it
	const qa = "c0ffee00-0000-4000-8000-000000000100"
	cases := map[string]struct {
		relocate func(brain string) string
		wantErr  string
	}{
		"symlinked parent prefix": {},
		"symlinked coordinator conversation": {
			relocate: func(brain string) string { return filepath.Join(brain, agyCoordinator) },
			wantErr:  "without symlinks",
		},
		"symlinked coordinator transcript": {
			relocate: func(brain string) string {
				return filepath.Join(brain, agyCoordinator, ".system_generated", "logs", "transcript_full.jsonl")
			},
			wantErr: "bounded regular file",
		},
		"symlinked inbox directory": {
			relocate: func(brain string) string { return filepath.Join(brain, agyCoordinator, ".system_generated", "messages") },
			wantErr:  "without symlinks",
		},
		"symlinked inbox message": {
			relocate: func(brain string) string {
				return filepath.Join(brain, agyCoordinator, ".system_generated", "messages", "msg-0.json")
			},
			wantErr: "bounded regular file",
		},
		"symlinked child conversation": {
			relocate: func(brain string) string { return filepath.Join(brain, qa) },
			wantErr:  "without symlinks",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := newAgyAudit(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			realGemini := filepath.Join(root, "secure", ".gemini")
			realBrain := filepath.Join(realGemini, "antigravity-cli", "brain")
			require.NoError(t, os.MkdirAll(filepath.Dir(realBrain), 0o755))
			require.NoError(t, os.Rename(a.brain, realBrain))
			a.brain = realBrain
			a.write(t)

			home := filepath.Join(root, "home")
			require.NoError(t, os.MkdirAll(home, 0o755))
			require.NoError(t, os.Symlink(realGemini, filepath.Join(home, ".gemini")))

			if tc.relocate != nil {
				target := tc.relocate(realBrain)
				moved := filepath.Join(root, "outside", filepath.Base(target))
				require.NoError(t, os.MkdirAll(filepath.Dir(moved), 0o755))
				require.NoError(t, os.Rename(target, moved))
				require.NoError(t, os.Symlink(moved, target))
			}

			activity := transcript.Activity{AntigravityBrain: transcript.AntigravityBrain(home)}
			run := domain.Run{Harness: domain.HarnessAntigravity, AgentSession: agyCoordinator, WorktreeBase: a.base}

			audits, err := activity.VerifyAudits(t.Context(), transcript.AuditData{Run: run, Reports: a.reports})

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, audits, 2)
		})
	}
}

func TestNativeAntigravityAuditsTolerateCrashZeroedFilesAndRejectCorruptJSON(t *testing.T) {
	// fails when ext4 crash-zeroed inbox/transcript bytes break audit verification or when non-NUL corrupt JSON slips past
	const reviewer = "c0ffee00-0000-4000-8000-000000000101"
	nuls := bytes.Repeat([]byte{0}, 1960)
	cases := map[string]struct {
		mutate  func(t *testing.T, a *agyAudit)
		wantErr string
	}{
		"empty 0-byte inbox message skipped": {
			mutate: func(t *testing.T, a *agyAudit) {
				require.NoError(t, os.WriteFile(filepath.Join(a.brain, agyCoordinator, ".system_generated", "messages", "crash-empty.json"), nil, 0o644))
			},
		},
		"all-NUL inbox message skipped": {
			mutate: func(t *testing.T, a *agyAudit) {
				require.NoError(t, os.WriteFile(filepath.Join(a.brain, agyCoordinator, ".system_generated", "messages", "crash-nul.json"), nuls, 0o644))
			},
		},
		"malformed inbox message fails": {
			mutate: func(t *testing.T, a *agyAudit) {
				require.NoError(t, os.WriteFile(filepath.Join(a.brain, agyCoordinator, ".system_generated", "messages", "corrupt.json"), []byte("{corrupt"), 0o644))
			},
			wantErr: "cannot decode native message corrupt.json",
		},
		"whitespace-only inbox message fails": {
			mutate: func(t *testing.T, a *agyAudit) {
				require.NoError(t, os.WriteFile(filepath.Join(a.brain, agyCoordinator, ".system_generated", "messages", "spaces.json"), []byte("   \n"), 0o644))
			},
			wantErr: "cannot decode native message spaces.json",
		},
		"all-NUL transcript tail without newline skipped": {
			mutate: func(t *testing.T, a *agyAudit) {
				path := filepath.Join(a.brain, reviewer, ".system_generated", "logs", "transcript_full.jsonl")
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, append(data, nuls...), 0o644))
			},
		},
		"leading-NUL resumed append transcript step decoded": {
			mutate: func(t *testing.T, a *agyAudit) {
				path := filepath.Join(a.brain, reviewer, ".system_generated", "logs", "transcript_full.jsonl")
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, append(append([]byte(nil), nuls...), data...), 0o644))
			},
		},
		"non-NUL corrupt transcript line fails": {
			mutate: func(t *testing.T, a *agyAudit) {
				path := filepath.Join(a.brain, reviewer, ".system_generated", "logs", "transcript_full.jsonl")
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, append(data, []byte("{corrupt\n")...), 0o644))
			},
			wantErr: "cannot decode agy transcript step",
		},
		"leading-NUL corrupt transcript line fails": {
			mutate: func(t *testing.T, a *agyAudit) {
				path := filepath.Join(a.brain, reviewer, ".system_generated", "logs", "transcript_full.jsonl")
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, append(data, append(append([]byte(nil), nuls...), []byte("{corrupt\n")...)...), 0o644))
			},
			wantErr: "cannot decode agy transcript step",
		},
		"trailing-NUL after valid JSON transcript line fails": {
			mutate: func(t *testing.T, a *agyAudit) {
				path := filepath.Join(a.brain, reviewer, ".system_generated", "logs", "transcript_full.jsonl")
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				nl := bytes.IndexByte(data, '\n')
				require.Greater(t, nl, 0)
				mutated := append(append([]byte(nil), data[:nl]...), 0)
				mutated = append(mutated, data[nl:]...)
				require.NoError(t, os.WriteFile(path, mutated, 0o644))
			},
			wantErr: "cannot decode agy transcript step",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := newAgyAudit(t)
			a.write(t)
			tc.mutate(t, a)

			activity := transcript.Activity{AntigravityBrain: a.brain}
			run := domain.Run{Harness: domain.HarnessAntigravity, AgentSession: agyCoordinator, WorktreeBase: a.base}

			audits, err := activity.VerifyAudits(t.Context(), transcript.AuditData{Run: run, Reports: a.reports})

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, audits, 2)
		})
	}
}
