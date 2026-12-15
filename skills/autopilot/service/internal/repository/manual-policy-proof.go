package repository

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ApplyManualPolicyData struct {
	Run domain.Run
	Previous domain.RedBase
	Next domain.RedBase
	Now time.Time
}

func (r *Run) ApplyManualPolicy(ctx context.Context, d ApplyManualPolicyData) error {
	if d.Previous.Repo != d.Next.Repo || d.Previous.BaseSHA != d.Next.BaseSHA || d.Previous.TestsSHA != d.Next.TestsSHA ||
		!reflect.DeepEqual(d.Previous.TestIDs, d.Next.TestIDs) || !reflect.DeepEqual(d.Previous.QAFiles, d.Next.QAFiles) {
		return errors.New("scope correction cannot replace automated proof identity")
	}
	if len(d.Previous.CriteriaTests) != len(d.Next.CriteriaTests) { return errors.New("scope correction cannot add or drop proof claims") }
	for i, old := range d.Previous.CriteriaTests {
		next := d.Next.CriteriaTests[i]
		if old.Requirement == "manual" {
			if len(old.ManualCases) != len(next.ManualCases) { return errors.New("scope correction cannot change manual coverage kinds") }
			for kind, checks := range old.ManualCases {
				if len(checks) != len(next.ManualCases[kind]) { return errors.New("scope correction cannot change manual coverage counts") }
			}
			next.Manual, next.ManualCases = old.Manual, old.ManualCases
		}
		if !reflect.DeepEqual(old, next) { return errors.New("scope correction cannot change automated, retained or pending proof metadata") }
	}
	old := make([]string, 4)
	for i, list := range []any{d.Previous.TestIDs, d.Previous.QAFiles, d.Previous.CriteriaTests, d.Previous.ReProofs} {
		encoded, err := encodeList(list)
		if err != nil { return fmt.Errorf("cannot encode original scope proof: %w", err) }
		old[i] = encoded
	}
	claims, err := encodeList(d.Next.CriteriaTests)
	if err != nil { return fmt.Errorf("cannot encode corrected obligations: %w", err) }
	history, err := encodeList(d.Next.ReProofs)
	if err != nil { return fmt.Errorf("cannot encode scope audit reference: %w", err) }
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET red_criteria_tests = ?, red_reproofs = ?, updated_at = ?
WHERE issue_key = ? AND repo = ? AND red_base_sha = ? AND red_tests_sha = ?
AND red_test_ids = ? AND red_qa_files = ? AND red_criteria_tests = ? AND red_reproofs = ?
AND NOT EXISTS (SELECT 1 FROM fixture_generation WHERE issue_key = ? AND repo = ?)
AND EXISTS (SELECT 1 FROM run WHERE issue_key = ? AND ended_at IS NULL AND channel_id = ? AND thread_ts = ?
AND worktree_base = ? AND session_id = ? AND agent_session = ?)`,
		claims, history, formatTime(d.Now), d.Run.IssueKey, d.Next.Repo, d.Previous.BaseSHA, d.Previous.TestsSHA,
		old[0], old[1], old[2], old[3], d.Run.IssueKey, d.Next.Repo, d.Run.IssueKey, d.Run.ChannelID, d.Run.ThreadTS,
		d.Run.WorktreeBase, d.Run.SessionID, d.Run.AgentSession)
	if err != nil { return fmt.Errorf("cannot commit source-bound scope correction: %w", err) }
	return requireAffected(result, "scope correction: run or original proof changed")
}
