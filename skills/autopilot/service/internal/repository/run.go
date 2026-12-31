package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

const runColumns = `issue_key, product, channel_id, request_ts, thread_ts, card_ts, session_id, agent_session, worktree_base,
phase, previous_phase, last_post_at, ended_at, created_at, updated_at, pause, pause_hit, paused_pids, priority, issue_created_at, provider, model, harness, aside_at, aside_until, aside_reason`

type Run struct {
	db *sql.DB
}

func NewRun(db *sql.DB) *Run {
	return &Run{db: db}
}

// Create refuses a repeated issue key or a repeated (channel, request ts) with ErrAlreadyExists.
func (r *Run) Create(ctx context.Context, run domain.Run, now time.Time) (domain.Run, error) {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO run (issue_key, product, channel_id, request_ts, thread_ts, card_ts, session_id, worktree_base,
    phase, previous_phase, created_at, updated_at, issue_created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.IssueKey, run.Product, run.ChannelID, run.RequestTS, run.ThreadTS, run.CardTS, run.SessionID, run.WorktreeBase,
		run.Phase, run.PreviousPhase, formatTime(now), formatTime(now),
		sql.NullString{String: run.IssueCreatedAt.UTC().Format(time.RFC3339Nano), Valid: !run.IssueCreatedAt.IsZero()})
	if isUniqueViolation(err) {
		return domain.Run{}, fmt.Errorf("run %s in channel %s at %s: %w", run.IssueKey, run.ChannelID, run.RequestTS, domain.ErrAlreadyExists)
	}
	if err != nil {
		return domain.Run{}, fmt.Errorf("cannot create run %s: %w", run.IssueKey, err)
	}
	return r.FindByKey(ctx, run.IssueKey)
}

func (r *Run) FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error) {
	run, err := scanRun(r.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM run WHERE issue_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Run{}, fmt.Errorf("run %s: %w", key, domain.ErrNotFound)
	}
	if err != nil {
		return domain.Run{}, fmt.Errorf("cannot find run %s: %w", key, err)
	}
	return run, nil
}

func (r *Run) FindByRequest(ctx context.Context, channelID, requestTS string) (domain.Run, error) {
	run, err := scanRun(r.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM run WHERE channel_id = ? AND request_ts = ?`, channelID, requestTS))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Run{}, fmt.Errorf("run for request %s at %s: %w", channelID, requestTS, domain.ErrNotFound)
	}
	if err != nil {
		return domain.Run{}, fmt.Errorf("cannot find run for request %s at %s: %w", channelID, requestTS, err)
	}
	return run, nil
}

// ListActive lists the runs that have not ended: the highest Linear priority first and no priority last, then the
// oldest. The QA lane goes to the runs in this order.
func (r *Run) ListActive(ctx context.Context) ([]domain.Run, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+runColumns+` FROM run WHERE ended_at IS NULL
ORDER BY CASE priority WHEN 0 THEN 5 ELSE priority END, created_at, issue_key`)
	if err != nil {
		return nil, fmt.Errorf("cannot list active runs: %w", err)
	}
	defer rows.Close() //nolint:errcheck // a read cursor; Err() below reports the failure
	var runs []domain.Run
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("cannot read active run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list active runs: %w", err)
	}
	return runs, nil
}

// SetPhase moves the current phase to previous_phase and stores the new one.
func (r *Run) SetPhase(ctx context.Context, key domain.IssueKey, phase domain.Phase, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET previous_phase = phase, phase = ?, updated_at = ? WHERE issue_key = ?`,
		phase, formatTime(now), key)
}

func (r *Run) SetCardTS(ctx context.Context, key domain.IssueKey, cardTS string, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET card_ts = ?, updated_at = ? WHERE issue_key = ?`, cardTS, formatTime(now), key)
}

func (r *Run) SetSession(ctx context.Context, key domain.IssueKey, sessionID, worktreeBase string, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET session_id = ?, worktree_base = ?, updated_at = ? WHERE issue_key = ?`,
		sessionID, worktreeBase, formatTime(now), key)
}

func (r *Run) SetAgentSession(ctx context.Context, key domain.IssueKey, agentSession string, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET agent_session = ?, updated_at = ? WHERE issue_key = ?`,
		agentSession, formatTime(now), key)
}

// SetProvider stores the OpenCode provider of the run.
func (r *Run) SetProvider(ctx context.Context, key domain.IssueKey, provider string, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET provider = ?, updated_at = ? WHERE issue_key = ?`, provider, formatTime(now), key)
}

// SetHarness stores the harness of the newest run session.
func (r *Run) SetHarness(ctx context.Context, key domain.IssueKey, harness string, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET harness = ?, updated_at = ? WHERE issue_key = ?`, harness, formatTime(now), key)
}

// SetModel stores the OpenCode model of the run.
func (r *Run) SetModel(ctx context.Context, key domain.IssueKey, model string, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET model = ?, updated_at = ? WHERE issue_key = ?`, model, formatTime(now), key)
}

func (r *Run) SetLastPostAt(ctx context.Context, key domain.IssueKey, at time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET last_post_at = ?, updated_at = ? WHERE issue_key = ?`, formatTime(at), formatTime(at), key)
}

// SetPriority stores the Linear priority of the run's issue.
func (r *Run) SetPriority(ctx context.Context, key domain.IssueKey, priority domain.Priority, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET priority = ?, updated_at = ? WHERE issue_key = ?`, priority, formatTime(now), key)
}

func (r *Run) SetIssueCreatedAt(ctx context.Context, key domain.IssueKey, createdAt, now time.Time) error {
	if createdAt.IsZero() {
		return errors.New("tracker issue creation time is unknown")
	}
	return r.exec(ctx, key, `UPDATE run SET issue_created_at = ?, updated_at = ? WHERE issue_key = ?`,
		createdAt.UTC().Format(time.RFC3339Nano), formatTime(now), key)
}

// SetPause stores how the resource watch holds the run. PauseNone clears the hit and the stopped processes too.
func (r *Run) SetPause(ctx context.Context, key domain.IssueKey, pause domain.Pause, pids []int, now time.Time) error {
	if pids == nil {
		pids = []int{}
	}
	encoded, err := json.Marshal(pids)
	if err != nil {
		return fmt.Errorf("cannot encode the paused processes of run %s: %w", key, err)
	}
	if pause == domain.PauseNone {
		return r.exec(ctx, key, `UPDATE run SET pause = '', pause_hit = 0, paused_pids = '[]', updated_at = ? WHERE issue_key = ?`,
			formatTime(now), key)
	}
	return r.exec(ctx, key, `UPDATE run SET pause = ?, paused_pids = ?, updated_at = ? WHERE issue_key = ?`,
		pause, string(encoded), formatTime(now), key)
}

// SetAside sets the run aside: the scheduler skips it until aside.Until, or until the owner replies when it is zero.
func (r *Run) SetAside(ctx context.Context, key domain.IssueKey, aside domain.Aside, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET aside_at = ?, aside_until = ?, aside_reason = ?, updated_at = ? WHERE issue_key = ?`,
		formatTime(aside.At), formatOptionalTime(aside.Until), aside.Reason, formatTime(now), key)
}

// EndAside takes the run back into the schedule; the pause stays for the caller to clear.
func (r *Run) EndAside(ctx context.Context, key domain.IssueKey, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET aside_at = NULL, aside_until = NULL, aside_reason = '', updated_at = ? WHERE issue_key = ?`,
		formatTime(now), key)
}

// SetPauseHit records that a step of the paused run was refused.
func (r *Run) SetPauseHit(ctx context.Context, key domain.IssueKey, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET pause_hit = 1, updated_at = ? WHERE issue_key = ? AND pause != ''`, formatTime(now), key)
}

// ListPaused lists the paused runs, the ended ones too: a run that ended while paused still holds stopped processes.
func (r *Run) ListPaused(ctx context.Context) ([]domain.Run, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+runColumns+` FROM run WHERE pause != '' ORDER BY created_at, issue_key`)
	if err != nil {
		return nil, fmt.Errorf("cannot list paused runs: %w", err)
	}
	defer rows.Close() //nolint:errcheck // a read cursor; Err() below reports the failure
	var runs []domain.Run
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("cannot read paused run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list paused runs: %w", err)
	}
	return runs, nil
}

// Reopen starts an ended run again at phase: its session, card, pause, PRs, loops, verdicts and host wait are cleared, and
// its issue key, channel and thread stay.
func (r *Run) Reopen(ctx context.Context, key domain.IssueKey, phase domain.Phase, now time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cannot reopen run %s: %w", key, err)
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after the commit
	var generations int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixture_generation WHERE issue_key = ?`, key).Scan(&generations); err != nil { return fmt.Errorf("cannot check fixture history before reopening: %w", err) }
	if generations != 0 { return errors.New("cannot reopen a run with immutable fixture generations") }
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM proof_migration WHERE issue_key = ?`, key).Scan(&generations); err != nil { return fmt.Errorf("cannot check migration history before reopening: %w", err) }
	if generations != 0 { return errors.New("cannot reopen a run with immutable proof migrations") }
	res, err := tx.ExecContext(ctx, `
UPDATE run SET ended_at = NULL, phase = ?, previous_phase = '', card_ts = '', session_id = '', worktree_base = '',
    agent_session = '', pause = '', pause_hit = 0, paused_pids = '[]', last_post_at = NULL,
    aside_at = NULL, aside_until = NULL, aside_reason = '',
    cards_reconciled_at = NULL, cards_reconciliation_requested_at = NULL, updated_at = ?
WHERE issue_key = ?`, phase, formatTime(now), key)
	if err != nil {
		return fmt.Errorf("cannot reopen run %s: %w", key, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("cannot reopen run %s: %w", key, domain.ErrNotFound)
	}
	for _, table := range []string{"run_repo", "run_loop", "verdict", "host_wait"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE issue_key = ?`, key); err != nil {
			return fmt.Errorf("cannot clear %s of run %s: %w", table, key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cannot reopen run %s: %w", key, err)
	}
	return nil
}

func (r *Run) End(ctx context.Context, key domain.IssueKey, now time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET
cards_reconciliation_requested_at = CASE WHEN ended_at IS NULL THEN ? ELSE cards_reconciliation_requested_at END,
cards_reconciled_at = CASE WHEN ended_at IS NULL THEN NULL ELSE cards_reconciled_at END,
ended_at = ?, updated_at = ? WHERE issue_key = ?`, formatTime(now), formatTime(now), formatTime(now), key)
}

// IncLoop adds one to the loop's count and returns the new count.
func (r *Run) IncLoop(ctx context.Context, key domain.IssueKey, loop domain.Loop, now time.Time) (int, error) {
	var count int
	err := r.db.QueryRowContext(ctx, `
INSERT INTO run_loop (issue_key, loop, count, updated_at) VALUES (?, ?, 1, ?)
ON CONFLICT (issue_key, loop) DO UPDATE SET count = count + 1, updated_at = excluded.updated_at
RETURNING count`, key, loop, formatTime(now)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("cannot count %s loop of run %s: %w", loop, key, err)
	}
	return count, nil
}

// ResetLoops sets the count of the given loops back to zero.
func (r *Run) ResetLoops(ctx context.Context, key domain.IssueKey, loops ...domain.Loop) error {
	for _, loop := range loops {
		if _, err := r.db.ExecContext(ctx, `DELETE FROM run_loop WHERE issue_key = ? AND loop = ?`, key, loop); err != nil {
			return fmt.Errorf("cannot reset %s loop of run %s: %w", loop, key, err)
		}
	}
	return nil
}

// MarkOwnerRound records that owner feedback reached the run, so its next loop-back is an owner round.
func (r *Run) MarkOwnerRound(ctx context.Context, key domain.IssueKey, now time.Time) error {
	if _, err := r.IncLoop(ctx, key, domain.LoopOwner, now); err != nil {
		return fmt.Errorf("cannot mark the owner round of run %s: %w", key, err)
	}
	return nil
}

// TakeOwnerRound clears the owner round mark of the run and tells whether it was set.
func (r *Run) TakeOwnerRound(ctx context.Context, key domain.IssueKey) (bool, error) {
	res, err := r.db.ExecContext(ctx, `DELETE FROM run_loop WHERE issue_key = ? AND loop = ?`, key, domain.LoopOwner)
	if err != nil {
		return false, fmt.Errorf("cannot take the owner round of run %s: %w", key, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("cannot take the owner round of run %s: %w", key, err)
	}
	return n > 0, nil
}

func (r *Run) Loops(ctx context.Context, key domain.IssueKey) (map[domain.Loop]int, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT loop, count FROM run_loop WHERE issue_key = ?`, key)
	if err != nil {
		return nil, fmt.Errorf("cannot list loops of run %s: %w", key, err)
	}
	defer rows.Close() //nolint:errcheck // a read cursor; Err() below reports the failure
	loops := map[domain.Loop]int{}
	for rows.Next() {
		var loop domain.Loop
		var count int
		if err := rows.Scan(&loop, &count); err != nil {
			return nil, fmt.Errorf("cannot read loop of run %s: %w", key, err)
		}
		loops[loop] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list loops of run %s: %w", key, err)
	}
	return loops, nil
}

// SetRedBase stores the red proof of one repo; a second red proof for the same repo replaces the first.
func (r *Run) SetRedBase(ctx context.Context, key domain.IssueKey, red domain.RedBase, now time.Time) error {
	var generations int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixture_generation WHERE issue_key = ? AND repo = ?`, key, red.Repo).Scan(&generations); err != nil { return fmt.Errorf("cannot check fixture proof mode: %w", err) }
	if generations != 0 { return errors.New("fixture generations require their explicit acceptance command") }
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proof_migration WHERE issue_key = ? AND repo = ?`, key, red.Repo).Scan(&generations); err != nil { return fmt.Errorf("cannot check ordinary migration proof mode: %w", err) }
	if generations != 0 { return errors.New("ordinary migrations preserve their original proof and require explicit acceptance") }
	lists := make([]string, 5)
	for i, list := range []any{red.TestIDs, red.QAFiles, red.CriteriaTests, red.ReProofs, red.UpstreamTestIDs} {
		encoded, err := encodeList(list)
		if err != nil {
			return fmt.Errorf("cannot encode the red proof of %s in run %s: %w", red.Repo, key, err)
		}
		lists[i] = encoded
	}
	_, err := r.db.ExecContext(ctx, `
INSERT INTO run_repo (issue_key, repo, red_base_sha, red_tests_sha, red_test_ids, red_qa_files, red_criteria_tests, red_reproofs,
    red_upstream_sha, red_upstream_test_ids, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (issue_key, repo) DO UPDATE SET
    red_base_sha = excluded.red_base_sha, red_tests_sha = excluded.red_tests_sha, red_test_ids = excluded.red_test_ids,
    red_qa_files = excluded.red_qa_files, red_criteria_tests = excluded.red_criteria_tests, red_reproofs = excluded.red_reproofs,
    red_upstream_sha = excluded.red_upstream_sha, red_upstream_test_ids = excluded.red_upstream_test_ids,
    updated_at = excluded.updated_at`,
		key, red.Repo, red.BaseSHA, red.TestsSHA, lists[0], lists[1], lists[2], lists[3], red.UpstreamSHA, lists[4], formatTime(now), formatTime(now))
	if err != nil {
		return fmt.Errorf("cannot store red base of %s in run %s: %w", red.Repo, key, err)
	}
	return nil
}

// SetPR stores the PR URL of one repo; a repo without a red proof, such as a config-only change, gets a row here.
func (r *Run) SetPR(ctx context.Context, key domain.IssueKey, repo, prURL string, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO run_repo (issue_key, repo, pr_url, created_at, updated_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (issue_key, repo) DO UPDATE SET pr_url = excluded.pr_url, updated_at = excluded.updated_at`,
		key, repo, prURL, formatTime(now), formatTime(now))
	if err != nil {
		return fmt.Errorf("cannot store PR of %s in run %s: %w", repo, key, err)
	}
	return nil
}

// SetPRCard stores the posted card of a repo's PR.
func (r *Run) SetPRCard(ctx context.Context, key domain.IssueKey, repo string, card domain.PRCard, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET pr_card_ts = ?, pr_card_text = ?, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		card.TS, card.Text, formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the PR card of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetPRWatch stores the poll state of a repo's PR and stamps the row with now; a repo without a row gets one.
func (r *Run) SetPRWatch(ctx context.Context, key domain.IssueKey, repo string, w domain.PRWatch, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO run_repo (issue_key, repo, pr_state, pr_last_comment_id, pr_conflict_sha, pr_checked_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (issue_key, repo) DO UPDATE SET
    pr_state = excluded.pr_state, pr_last_comment_id = excluded.pr_last_comment_id,
    pr_conflict_sha = excluded.pr_conflict_sha, pr_checked_at = excluded.pr_checked_at, updated_at = excluded.updated_at`,
		key, repo, w.State, w.LastCommentID, w.ConflictSHA, formatOptionalTime(w.CheckedAt), formatTime(now), formatTime(now))
	if err != nil {
		return fmt.Errorf("cannot store PR watch of %s in run %s: %w", repo, key, err)
	}
	return nil
}

// SetMergeWanted stores whether the PR watch merges a repo's PR once it can.
func (r *Run) SetMergeWanted(ctx context.Context, key domain.IssueKey, repo string, wanted bool, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET merge_wanted = ?, merge_wanted_sha = '', merge_wanted_by_owner = 0, merge_wanted_catch_up = 0, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		wanted, formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the merge wish of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetAutoMergeWanted makes the PR watch merge a repo's PR once it can, but only at the head commit sha.
func (r *Run) SetAutoMergeWanted(ctx context.Context, key domain.IssueKey, repo, sha string, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET merge_wanted = 1, merge_wanted_sha = ?, merge_wanted_by_owner = 0, merge_wanted_catch_up = 0, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		sha, formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the auto merge wish of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetOwnerMergeWanted makes the PR watch merge a repo's PR once it can, but only at the head commit sha that the
// owner authorized.
func (r *Run) SetOwnerMergeWanted(ctx context.Context, key domain.IssueKey, repo, sha string, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET merge_wanted = 1, merge_wanted_sha = ?, merge_wanted_by_owner = 1, merge_wanted_catch_up = 0, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		sha, formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the owner's merge wish of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetClickMergeWanted makes the PR watch merge a repo's PR once it can, at the head commit sha of the owner's Merge
// click or at a catch-up merge of sha that passed the light merge gate.
func (r *Run) SetClickMergeWanted(ctx context.Context, key domain.IssueKey, repo, sha string, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET merge_wanted = 1, merge_wanted_sha = ?, merge_wanted_by_owner = 1, merge_wanted_catch_up = 1, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		sha, formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the owner's merge click of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetStack stores the PR that a repo's PR is stacked on; a zero parent means its base is the default branch.
func (r *Run) SetStack(ctx context.Context, key domain.IssueKey, repo string, parent domain.StackParent, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET stack_key = ?, stack_pr_url = ?, stack_branch = ?, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		parent.IssueKey, parent.PRURL, parent.Branch, formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the stack parent of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetMergeAfter stores the lower PR that the thread was told must merge before a repo's PR.
func (r *Run) SetMergeAfter(ctx context.Context, key domain.IssueKey, repo, parent string, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET merge_after = ?, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		parent, formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the merge order of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetMerge stores the merge of a repo's PR; a repo without a row gets one. It never clears a skipped build that
// SetBuildSkipped stored, so a poll that read the row before the flag cannot drop it.
func (r *Run) SetMerge(ctx context.Context, key domain.IssueKey, repo string, m domain.Merge, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO run_repo (issue_key, repo, branch, merge_sha, deploy_state, merged_at, deploy_retried_at, merge_build_skipped, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (issue_key, repo) DO UPDATE SET
    branch = excluded.branch, merge_sha = excluded.merge_sha, deploy_state = excluded.deploy_state,
    merged_at = excluded.merged_at, deploy_retried_at = excluded.deploy_retried_at,
    merge_build_skipped = MAX(run_repo.merge_build_skipped, excluded.merge_build_skipped), updated_at = excluded.updated_at`,
		key, repo, m.Branch, m.SHA, m.DeployState, formatOptionalTime(m.At), formatOptionalTime(m.RetriedAt), m.BuildSkipped, formatTime(now), formatTime(now))
	if err != nil {
		return fmt.Errorf("cannot store the merge of %s in run %s: %w", repo, key, err)
	}
	return nil
}

// SetBuildSkipped stores that the merge of a repo carried the skip-build marker of a batch merge.
func (r *Run) SetBuildSkipped(ctx context.Context, key domain.IssueKey, repo string, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET merge_build_skipped = 1, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the skipped build of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetDeployState stores where the deploy of a merged repo stands.
func (r *Run) SetDeployState(ctx context.Context, key domain.IssueKey, repo string, state domain.DeployState, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET deploy_state = ?, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		state, formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the deploy state of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// SetDeployRetried stores when the failed jobs of a merged repo's deploy were re-run.
func (r *Run) SetDeployRetried(ctx context.Context, key domain.IssueKey, repo string, now time.Time) error {
	result, err := r.db.ExecContext(ctx, `UPDATE run_repo SET deploy_retried_at = ?, updated_at = ? WHERE issue_key = ? AND repo = ?`,
		formatTime(now), formatTime(now), key, repo)
	if err != nil {
		return fmt.Errorf("cannot store the deploy retry of %s in run %s: %w", repo, key, err)
	}
	return requireAffected(result, fmt.Sprintf("repo %s of run %s", repo, key))
}

// PendingDeploys lists the merged repos whose deploy the deploy watch still waits for, with their runs.
func (r *Run) PendingDeploys(ctx context.Context) ([]domain.PendingDeploy, error) {
	keys, err := r.pendingDeployKeys(ctx)
	if err != nil {
		return nil, err
	}
	var pending []domain.PendingDeploy
	for _, key := range keys {
		run, err := r.FindByKey(ctx, key)
		if err != nil {
			return nil, err
		}
		repos, err := r.Repos(ctx, key)
		if err != nil {
			return nil, err
		}
		for _, repo := range repos {
			if repo.Merge.DeployState.Watched() {
				pending = append(pending, domain.PendingDeploy{Run: run, Repo: repo})
			}
		}
	}
	return pending, nil
}

func (r *Run) pendingDeployKeys(ctx context.Context) ([]domain.IssueKey, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT DISTINCT issue_key FROM run_repo WHERE deploy_state IN (?, ?) ORDER BY issue_key`,
		domain.DeployPending, domain.DeployFaulted)
	if err != nil {
		return nil, fmt.Errorf("cannot list pending deploys: %w", err)
	}
	defer rows.Close() //nolint:errcheck // a read cursor; Err() below reports the failure
	var keys []domain.IssueKey
	for rows.Next() {
		var key domain.IssueKey
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("cannot read pending deploy: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list pending deploys: %w", err)
	}
	return keys, nil
}

func (r *Run) Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT repo, red_base_sha, red_tests_sha, red_test_ids, red_qa_files, red_criteria_tests, red_reproofs, red_upstream_sha, red_upstream_test_ids, pr_url, pr_card_ts, pr_card_text, pr_state, pr_last_comment_id, pr_conflict_sha, pr_checked_at,
    merge_wanted, merge_wanted_sha, merge_wanted_by_owner, merge_wanted_catch_up, branch, merge_sha, deploy_state, merged_at, deploy_retried_at, merge_build_skipped, stack_key, stack_pr_url, stack_branch, merge_after
FROM run_repo WHERE issue_key = ? ORDER BY repo`, key)
	if err != nil {
		return nil, fmt.Errorf("cannot list repos of run %s: %w", key, err)
	}
	defer rows.Close() //nolint:errcheck // a read cursor; Err() below reports the failure
	var repos []domain.RunRepo
	for rows.Next() {
		var repo domain.RunRepo
		var checkedAt, mergedAt, retriedAt sql.NullString
		var ids, qaFiles, criteriaTests, reProofs, upstreamIDs string
		if err := rows.Scan(&repo.Repo, &repo.RedBaseSHA, &repo.RedTestsSHA, &ids, &qaFiles, &criteriaTests, &reProofs, &repo.RedUpstreamSHA, &upstreamIDs,
			&repo.PRURL, &repo.PRCard.TS, &repo.PRCard.Text, &repo.Watch.State, &repo.Watch.LastCommentID, &repo.Watch.ConflictSHA, &checkedAt,
			&repo.MergeWanted, &repo.MergeWantedSHA, &repo.MergeWantedByOwner, &repo.MergeWantedCatchUp, &repo.Merge.Branch, &repo.Merge.SHA, &repo.Merge.DeployState, &mergedAt, &retriedAt, &repo.Merge.BuildSkipped,
			&repo.Stack.IssueKey, &repo.Stack.PRURL, &repo.Stack.Branch, &repo.MergeAfter); err != nil {
			return nil, fmt.Errorf("cannot read repo of run %s: %w", key, err)
		}
		if repo.RedTestIDs, err = decodeStrings(ids); err != nil {
			return nil, fmt.Errorf("cannot read red test ids of run %s: %w", key, err)
		}
		if repo.RedQAFiles, err = decodeStrings(qaFiles); err != nil {
			return nil, fmt.Errorf("cannot read red QA files of run %s: %w", key, err)
		}
		if repo.RedReProofs, err = decodeStrings(reProofs); err != nil {
			return nil, fmt.Errorf("cannot read red re-proofs of run %s: %w", key, err)
		}
		if repo.RedUpstreamTestIDs, err = decodeStrings(upstreamIDs); err != nil {
			return nil, fmt.Errorf("cannot read red tests satisfied by upstream of run %s: %w", key, err)
		}
		if err := json.Unmarshal([]byte(criteriaTests), &repo.RedCriteriaTests); err != nil {
			return nil, fmt.Errorf("cannot read red criteria tests of run %s: %w", key, err)
		}
		if len(repo.RedCriteriaTests) == 0 {
			repo.RedCriteriaTests = nil
		}
		if repo.Watch.CheckedAt, err = parseOptionalTime(checkedAt); err != nil {
			return nil, fmt.Errorf("cannot read repo of run %s: %w", key, err)
		}
		if repo.Merge.At, err = parseOptionalTime(mergedAt); err != nil {
			return nil, fmt.Errorf("cannot read repo of run %s: %w", key, err)
		}
		if repo.Merge.RetriedAt, err = parseOptionalTime(retriedAt); err != nil {
			return nil, fmt.Errorf("cannot read repo of run %s: %w", key, err)
		}
		repos = append(repos, repo)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list repos of run %s: %w", key, err)
	}
	rows.Close()
	for i := range repos {
		migration, err := NewProofMigration(r.db).Latest(ctx, key, repos[i].Repo)
		if err != nil { return nil, fmt.Errorf("cannot read active ordinary migration: %w", err) }
		if migration.ID != "" { repos[i].Migration = &migration }
		generation, err := NewFixture(r.db).Latest(ctx, key, repos[i].Repo)
		if err != nil { return nil, err }
		if generation.ID == "" { continue }
		repos[i].Fixture = &generation
		proof := generation.Proof
		if proof.TestsSHA == "" { proof = generation.Predecessor }
		repos[i].RedBaseSHA, repos[i].RedTestsSHA = proof.BaseSHA, proof.TestsSHA
		repos[i].RedTestIDs, repos[i].RedQAFiles = proof.TestIDs, proof.QAFiles
		repos[i].RedCriteriaTests, repos[i].RedReProofs = proof.CriteriaTests, proof.ReProofs
	}
	return repos, nil
}

func (r *Run) exec(ctx context.Context, key domain.IssueKey, query string, args ...any) error {
	result, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("cannot update run %s: %w", key, err)
	}
	return requireAffected(result, fmt.Sprintf("run %s", key))
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRun(row rowScanner) (domain.Run, error) {
	var run domain.Run
	var lastPostAt, endedAt, issueCreatedAt, asideAt, asideUntil sql.NullString
	var createdAt, updatedAt, pausedPIDs string
	err := row.Scan(&run.IssueKey, &run.Product, &run.ChannelID, &run.RequestTS, &run.ThreadTS, &run.CardTS, &run.SessionID,
		&run.AgentSession, &run.WorktreeBase, &run.Phase, &run.PreviousPhase, &lastPostAt, &endedAt, &createdAt, &updatedAt,
		&run.Pause, &run.PauseHit, &pausedPIDs, &run.Priority, &issueCreatedAt, &run.Provider, &run.Model, &run.Harness,
		&asideAt, &asideUntil, &run.Aside.Reason)
	if err != nil {
		return domain.Run{}, err
	}
	if pausedPIDs == "[]" {
		pausedPIDs = "null"
	}
	if err := json.Unmarshal([]byte(pausedPIDs), &run.PausedPIDs); err != nil {
		return domain.Run{}, fmt.Errorf("cannot read the paused processes of run %s: %w", run.IssueKey, err)
	}
	if run.LastPostAt, err = parseOptionalTime(lastPostAt); err != nil {
		return domain.Run{}, err
	}
	if run.EndedAt, err = parseOptionalTime(endedAt); err != nil {
		return domain.Run{}, err
	}
	if run.CreatedAt, err = parseTime(createdAt); err != nil {
		return domain.Run{}, err
	}
	if run.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return domain.Run{}, err
	}
	if run.IssueCreatedAt, err = parseOptionalTime(issueCreatedAt); err != nil {
		return domain.Run{}, err
	}
	if run.Aside.At, err = parseOptionalTime(asideAt); err != nil {
		return domain.Run{}, err
	}
	if run.Aside.Until, err = parseOptionalTime(asideUntil); err != nil {
		return domain.Run{}, err
	}
	return run, nil
}
