package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

func (r *Run) EndedWithUnreconciledCards(ctx context.Context) ([]domain.IssueKey, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT issue_key FROM run
WHERE ended_at IS NOT NULL AND cards_reconciliation_requested_at IS NOT NULL AND cards_reconciled_at IS NULL
AND (card_ts != '' OR EXISTS (SELECT 1 FROM run_repo WHERE run_repo.issue_key = run.issue_key AND pr_card_ts != ''))
ORDER BY cards_reconciliation_requested_at, issue_key LIMIT 2`)
	if err != nil {
		return nil, fmt.Errorf("cannot list ended runs with unreconciled cards: %w", err)
	}
	defer rows.Close()
	var keys []domain.IssueKey
	for rows.Next() {
		var key domain.IssueKey
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("cannot read an ended run with unreconciled cards: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list ended runs with unreconciled cards: %w", err)
	}
	return keys, nil
}

func (r *Run) SetCardsReconciled(ctx context.Context, key domain.IssueKey, at time.Time) error {
	if at.IsZero() {
		return fmt.Errorf("verified card reconciliation needs a readback time")
	}
	return r.exec(ctx, key, `UPDATE run SET cards_reconciled_at = ?
WHERE issue_key = ? AND ended_at IS NOT NULL AND cards_reconciliation_requested_at IS NOT NULL`, formatTime(at), key)
}

func (r *Run) RequestCardReconciliation(ctx context.Context, key domain.IssueKey, at time.Time) error {
	return r.exec(ctx, key, `UPDATE run SET cards_reconciliation_requested_at = ?, cards_reconciled_at = NULL
WHERE issue_key = ? AND ended_at IS NOT NULL`, formatTime(at), key)
}
