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
