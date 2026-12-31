package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

func (r *Run) StartSegment(ctx context.Context, seg domain.HarnessSegment) (domain.HarnessSegment, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.HarnessSegment{}, fmt.Errorf("cannot start harness segment for %s: %w", seg.IssueKey, err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	started := formatTime(seg.StartedAt)
	if _, err := tx.ExecContext(ctx,
		`UPDATE run_harness_segment SET ended_at = ? WHERE issue_key = ? AND ended_at IS NULL`,
		started, seg.IssueKey); err != nil {
		return domain.HarnessSegment{}, fmt.Errorf("cannot close open harness segment for %s: %w", seg.IssueKey, err)
	}
	var seq int
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) + 1 FROM run_harness_segment WHERE issue_key = ?`,
		seg.IssueKey).Scan(&seq); err != nil {
		return domain.HarnessSegment{}, fmt.Errorf("cannot allocate segment seq for %s: %w", seg.IssueKey, err)
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO run_harness_segment (issue_key, seq, harness, provider, model, agent_session, phase, trigger, decision_id, started_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		seg.IssueKey, seq, seg.Harness, seg.Provider, seg.Model, seg.AgentSession, seg.Phase, seg.Trigger, seg.DecisionID, started)
	if err != nil {
		return domain.HarnessSegment{}, fmt.Errorf("cannot insert harness segment for %s: %w", seg.IssueKey, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return domain.HarnessSegment{}, fmt.Errorf("cannot read harness segment id for %s: %w", seg.IssueKey, err)
	}
	if err := tx.Commit(); err != nil {
		return domain.HarnessSegment{}, fmt.Errorf("cannot commit harness segment for %s: %w", seg.IssueKey, err)
	}
	seg.ID = id
	seg.Seq = seq
	return seg, nil
}

func (r *Run) CloseSegment(ctx context.Context, key domain.IssueKey, endedAt time.Time) error {
	if _, err := r.db.ExecContext(ctx,
		`UPDATE run_harness_segment SET ended_at = ? WHERE issue_key = ? AND ended_at IS NULL`,
		formatTime(endedAt), key); err != nil {
		return fmt.Errorf("cannot close harness segment for %s: %w", key, err)
	}
	return nil
}

func (r *Run) ListSegments(ctx context.Context, key domain.IssueKey) ([]domain.HarnessSegment, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT id, issue_key, seq, harness, provider, model, agent_session, phase, trigger, decision_id, started_at, ended_at
FROM run_harness_segment WHERE issue_key = ? ORDER BY seq ASC`, key)
	if err != nil {
		return nil, fmt.Errorf("cannot list harness segments for %s: %w", key, err)
	}
	defer rows.Close() //nolint:errcheck // Err() below reports failure
	var out []domain.HarnessSegment
	for rows.Next() {
		var seg domain.HarnessSegment
		var startedAt string
		var endedAt sql.NullString
		if err := rows.Scan(&seg.ID, &seg.IssueKey, &seg.Seq, &seg.Harness, &seg.Provider, &seg.Model,
			&seg.AgentSession, &seg.Phase, &seg.Trigger, &seg.DecisionID, &startedAt, &endedAt); err != nil {
			return nil, fmt.Errorf("cannot read harness segment for %s: %w", key, err)
		}
		if seg.StartedAt, err = parseTime(startedAt); err != nil {
			return nil, err
		}
		if seg.EndedAt, err = parseOptionalTime(endedAt); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list harness segments for %s: %w", key, err)
	}
	return out, nil
}

func (r *Run) SwitchRunHarness(ctx context.Context, key domain.IssueKey, harness, provider, model string, now time.Time) error {
	return r.exec(ctx, key,
		`UPDATE run SET agent_session = '', harness = ?, provider = ?, model = ?, updated_at = ? WHERE issue_key = ?`,
		harness, provider, model, formatTime(now), key)
}

func (r *Run) HasLineageLock(ctx context.Context, key domain.IssueKey) (string, error) {
	var count int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixture_generation WHERE issue_key = ?`, key).Scan(&count); err != nil {
		return "", fmt.Errorf("cannot check fixture generation lock for %s: %w", key, err)
	}
	if count > 0 {
		return "active fixture generation", nil
	}
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proof_migration WHERE issue_key = ?`, key).Scan(&count); err != nil {
		return "", fmt.Errorf("cannot check proof migration lock for %s: %w", key, err)
	}
	if count > 0 {
		return "active proof migration", nil
	}
	return "", nil
}
