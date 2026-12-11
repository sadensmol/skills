package repository

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
)

// PhaseMoves lists the phase moves of every run of a product, the oldest first; triggers on run record them.
func (r *Run) PhaseMoves(ctx context.Context, product string) ([]domain.PhaseMove, error) {
	rows, err := r.db.QueryContext(ctx, `
SELECT p.issue_key, p.phase, p.at FROM run_phase p JOIN run ON run.issue_key = p.issue_key
WHERE run.product = ? ORDER BY julianday(p.at), p.id`, product)
	if err != nil {
		return nil, fmt.Errorf("cannot list the phase moves of %s: %w", product, err)
	}
	defer rows.Close() //nolint:errcheck // a read cursor; Err() below reports the failure
	var moves []domain.PhaseMove
	for rows.Next() {
		var m domain.PhaseMove
		var at string
		if err := rows.Scan(&m.IssueKey, &m.Phase, &at); err != nil {
			return nil, fmt.Errorf("cannot read a phase move: %w", err)
		}
		if m.At, err = parseTime(at); err != nil {
			return nil, err
		}
		moves = append(moves, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list the phase moves of %s: %w", product, err)
	}
	return moves, nil
}
