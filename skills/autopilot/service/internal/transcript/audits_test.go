package transcript_test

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
	"github.com/sadensmol/autopilot/tests"
	"github.com/stretchr/testify/require"
)

func TestProofMigrationAuditsRequireTheirOwnNativeCompletionAndOriginalRoles(t *testing.T) {
	for _, harness := range []string{"opencode", "claude", "antigravity"} {
		for _, change := range []string{"failure", "carryover", "fixture-marker", "wrong role", "wrong coordinator", "stale mission", "edited report", "undelivered completion"} {
			t.Run(fmt.Sprintf("%s/%s", harness, change), func(t *testing.T) {
				t.Parallel()
				base := physicalTempDir(t)
				reports := []string{filepath.Join(base, "qa.json"), filepath.Join(base, "reviewer.json")}
				kind := "failure"
				if change == "carryover" {
					kind = "carryover"
				}
				var bodies []string
				for i, report := range reports {
					audit := domain.ProofMigrationAudit{
						Version: 1, Kind: kind, BindingHash: strings.Repeat("a", 64),
						FailureReport: "failure.txt", FailureHash: strings.Repeat("b", 64),
						Files: map[string]domain.ProofMigrationDisposition{"tests/legacy_test.stub": {
							Reason: fmt.Sprintf("Independent role %d compared the original behavior with the feature owner.", i),
							Successors: []string{"tests/feature_test.stub"},
							Assertions: map[string]string{"unchanged possession": "feature TestKeep"},
							Expectations: map[string]string{"unchanged possession": "same exact slots"},
							AfterFormerFailures: map[string]string{"unchanged possession": "all later assertions execute"},
							Helpers: []string{"tests/strict-helper.stub"},
						}},
					}
					if kind == "carryover" {
						audit.Generation, audit.SHA, audit.ProposalHash = strings.Repeat("c", 64), strings.Repeat("d", 40), strings.Repeat("e", 64)
					}
					body, err := json.Marshal(audit)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(report, body, 0o600))
					bodies = append(bodies, string(body))
				}
				marker := kind
				if change == "fixture-marker" {
					marker = change
				}
				fx := tests.NewProofMigrationAuditFixture(t, tests.NativeAuditFixtureData{Base: base, Reports: reports, Bodies: bodies, Harness: harness}, marker)
				d := transcript.ProofMigrationAuditsData{Run: fx.Run, Reports: reports, After: 1, Kind: kind, BindingHash: strings.Repeat("a", 64)}
				if kind == "carryover" {
					d.Generation, d.SHA, d.ProposalHash = strings.Repeat("c", 64), strings.Repeat("d", 40), strings.Repeat("e", 64)
				}
				switch change {
				case "stale mission":
					d.After = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
				case "edited report":
					require.NoError(t, os.WriteFile(reports[1], []byte(fmt.Sprintf("%s\n", bodies[1])), 0o600))
				case "wrong coordinator":
					if fx.DB != nil {
						_, err := fx.DB.Exec(`update session_v2 set parent_id='other' where id='child-1'`)
						require.NoError(t, err)
					} else {
						d.Run.AgentSession = "c0ffee00-0000-4000-8000-000000000099"
					}
				case "wrong role", "undelivered completion":
					if fx.DB != nil {
						query := `update session_part set data=json_set(data,'$.state.input.agent','general') where call_id='call-1'`
						if change == "undelivered completion" {
							query = `delete from session_message where id='notice-1'`
						}
						_, err := fx.DB.Exec(query)
						require.NoError(t, err)
					} else if harness == "claude" {
						body, err := os.ReadFile(fx.Parent)
						require.NoError(t, err)
						old, replacement := "autopilot-reviewer", "general"
						if change == "undelivered completion" {
							old, replacement = "proof-migration failure", "copied completion"
						}
						require.NoError(t, os.WriteFile(fx.Parent, []byte(strings.ReplaceAll(string(body), old, replacement)), 0o600))
					} else {
						root := filepath.Join(fx.Activity.AntigravityBrain, fx.Run.AgentSession, ".system_generated")
						path := filepath.Join(root, "subagents", "c0ffee00-0000-4000-8000-000000000101.json")
						if change == "undelivered completion" {
							path = filepath.Join(root, "messages", "msg-1.json")
						}
						body, err := os.ReadFile(path)
						require.NoError(t, err)
						old, replacement := "autopilot-reviewer", "general"
						if change == "undelivered completion" {
							old, replacement = "send_message", "copied_text"
						}
						require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(body), old, replacement)), 0o600))
					}
				}

				if change == "fixture-marker" {
					_, err := fx.Activity.VerifyAudits(t.Context(), transcript.AuditData{Run: fx.Run, Reports: reports})
					require.Error(t, err)
					return
				}
				audits, err := fx.Activity.VerifyProofMigrationAudits(t.Context(), d)

				if change != "failure" && change != "carryover" {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				require.Len(t, audits, 2)
				require.NotEqual(t, audits[0].Child, audits[1].Child)
				require.Equal(t, audits[0].Coordinator, audits[1].Coordinator)
				for i, audit := range audits {
					require.Equal(t, fx.Run.NativeHarness(), audit.Harness)
					require.Equal(t, reports[i], audit.Report)
					require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(bodies[i]))), audit.ReportHash)
					require.NotEmpty(t, audit.Invocation)
					require.NotEmpty(t, audit.Write)
					require.NotEmpty(t, audit.Completion)
				}
			})
		}
	}
}

func TestOpenCodeOriginalLaunchSupportsCorroboratedMigratedRecords(t *testing.T) {
	for _, change := range []string{
		"current V2", "migrated original", "representations disagree", "duplicate originals",
		"missing retained part", "missing stored timing", "missing call timing", "malformed input",
		"role mismatch", "parent mismatch", "child mismatch", "producer mismatch", "message mismatch",
		"call mismatch", "continuation is not original", "malformed continuation", "child prompt mismatch",
		"unfinished latest write", "missing latest idle", "undelivered latest completion",
	} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			fx, d := continuedNativeAudit(t, "opencode")
			const prompt = "Complete the independent role mission."
			continuation := fmt.Sprintf("continuation-0-%d", tests.StartTime.UnixMilli())
			_, err := fx.DB.Exec(`update session_message set data=json_set(data,'$.agent','autopilot-qa')
				where id='prompt-0'`)
			require.NoError(t, err)
			var importedBody, retainedBody []byte
			if change != "current V2" {
				input := map[string]any{"subagent_type": "autopilot-qa", "description": "Independent fixture role mission", "prompt": prompt, "background": true}
				metadata := map[string]any{"parentSessionId": "coordinator", "sessionId": "child-0"}
				imported := tests.OpenCodeV2Tool(tests.OpenCodeV2ToolData{
					ID: "call-0", Name: "task", Status: "completed", Input: input, Metadata: metadata, Created: 10, Completed: 50,
				})
				retained := map[string]any{
					"id": "prt-original-qa", "sessionID": "coordinator", "messageID": "parent-message",
					"type": "tool", "callID": "call-0", "tool": "task",
					"state": map[string]any{"status": "completed", "input": input, "metadata": metadata, "time": map[string]any{"start": 10, "end": 50}},
				}
				importedBody, err = json.Marshal(imported)
				require.NoError(t, err)
				retainedBody, err = json.Marshal(retained)
				require.NoError(t, err)
				_, err = fx.DB.Exec(`create table part (
					id text primary key, session_id text not null, message_id text not null,
					time_created integer not null, time_updated integer not null, data text not null
				);
				delete from session_part where call_id='call-0';
				update session_message set data=json_set(data,'$.content',json_array(json(?1)))
					where id='parent-message';
				insert into part(id,session_id,message_id,time_created,time_updated,data)
					values('prt-original-qa','coordinator','parent-message',10,50,?2)`,
					string(importedBody), string(retainedBody))
				require.NoError(t, err)
			}
			query := ""
			switch change {
			case "representations disagree":
				query = `update part set data=json_set(data,'$.state.metadata.sessionId','different-child')`
			case "duplicate originals":
				_, err = fx.DB.Exec(`update session_message set data=json_insert(data,'$.content[#]',json(?1)) where id='parent-message';
					insert into part(id,session_id,message_id,time_created,time_updated,data)
					values('prt-duplicate-qa','coordinator','parent-message',10,50,?2)`,
					strings.ReplaceAll(string(importedBody), `"call-0"`, `"duplicate-call"`),
					strings.ReplaceAll(strings.ReplaceAll(string(retainedBody), `"call-0"`, `"duplicate-call"`), `"prt-original-qa"`, `"prt-duplicate-qa"`))
				require.NoError(t, err)
			case "missing retained part": query = `delete from part`
			case "missing stored timing": query = `update part set time_created=0`
			case "missing call timing":
				query = `update part set data=json_remove(data,'$.state.time.start');
					update session_message set data=json_remove(data,'$.content[0].time.created') where id='parent-message'`
			case "malformed input":
				query = `update part set data=json_set(data,'$.state.input','not an object');
					update session_message set data=json_set(data,'$.content[0].state.input','not an object') where id='parent-message'`
			case "role mismatch":
				query = `update part set data=json_set(data,'$.state.input.subagent_type','general');
					update session_message set data=json_set(data,'$.content[0].state.input.subagent_type','general') where id='parent-message'`
			case "parent mismatch": query = `update session_v2 set parent_id='different-coordinator' where id='child-0'`
			case "child mismatch":
				query = `update part set data=json_set(data,'$.state.metadata.sessionId','child-1');
					update session_message set data=json_set(data,'$.content[0].state.metadata.sessionId','child-1') where id='parent-message'`
			case "producer mismatch": query = `update session_message set data=json_set(data,'$.agent','general') where id='parent-message'`
			case "message mismatch": query = `update part set message_id='different-producer'`
			case "call mismatch": query = `update part set data=json_set(data,'$.callID','different-call')`
			case "continuation is not original":
				query = `update part set data=json_set(data,'$.state.input.task_id','child-0');
					update session_message set data=json_set(data,'$.content[0].state.input.task_id','child-0') where id='parent-message'`
			case "malformed continuation":
				query = `update part set data=json_set(data,'$.state.input.task_id',7);
					update session_message set data=json_set(data,'$.content[0].state.input.task_id',7) where id='parent-message'`
			case "child prompt mismatch": query = `update session_message set data=json_set(data,'$.text','not the original prompt') where id='prompt-0'`
			case "unfinished latest write":
				query = `update session_part set data=json_set(data,'$.state.status','running') where call_id='write-'||?1`
			case "missing latest idle": query = `delete from session_message where id='idle-'||?1`
			case "undelivered latest completion": query = `delete from session_message where id='notice-'||?1`
			}
			if query != "" {
				_, err = fx.DB.Exec(query, continuation)
				require.NoError(t, err)
			}

			audits, err := fx.Activity.VerifyAudits(t.Context(), d)
			if change != "current V2" && change != "migrated original" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, audits, 2)
			require.Equal(t, "coordinator", audits[0].Coordinator)
			require.Equal(t, "child-0", audits[0].Child)
			require.Equal(t, continuation, audits[0].Invocation)
			require.Equal(t, fmt.Sprintf("write-%s", continuation), audits[0].Write)
			require.Equal(t, fmt.Sprintf("notice-%s", continuation), audits[0].Completion)
			require.Equal(t, d.Reports[0], audits[0].Report)
			if change == "migrated original" {
				require.Contains(t, audits[0].Evidence, "prt-original-qa")
				require.Contains(t, audits[0].Evidence, `"tool":"task"`)
				require.Contains(t, audits[0].Evidence, `"name":"task"`)
			}
		})
	}
}
