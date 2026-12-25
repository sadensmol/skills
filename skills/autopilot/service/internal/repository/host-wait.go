package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

type HostWait struct {
	db *sql.DB
}

func NewHostWait(db *sql.DB) *HostWait {
	return &HostWait{db: db}
}

// Open records the host wait of a run; a new request replaces the open one.
func (h *HostWait) Open(ctx context.Context, key domain.IssueKey, request string, now time.Time) error {
	_, err := h.db.ExecContext(ctx, `
INSERT INTO host_wait (issue_key, request, created_at) VALUES (?, ?, ?)
ON CONFLICT (issue_key) DO UPDATE SET request = excluded.request, created_at = excluded.created_at, escalated_at = NULL`,
		key, request, formatTime(now))
	if err != nil {
		return fmt.Errorf("cannot record the host wait of run %s: %w", key, err)
	}
	return nil
}

func (h *HostWait) FindOpen(ctx context.Context, key domain.IssueKey) (domain.HostWait, error) {
	wait := domain.HostWait{IssueKey: key}
	var createdAt string
	var escalatedAt sql.NullString
	err := h.db.QueryRowContext(ctx, `SELECT request, created_at, escalated_at FROM host_wait WHERE issue_key = ?`, key).
		Scan(&wait.Request, &createdAt, &escalatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.HostWait{}, fmt.Errorf("host wait of run %s: %w", key, domain.ErrNotFound)
	}
	if err != nil {
		return domain.HostWait{}, fmt.Errorf("cannot find the host wait of run %s: %w", key, err)
	}
	if wait.CreatedAt, err = parseTime(createdAt); err != nil {
		return domain.HostWait{}, err
	}
	if wait.EscalatedAt, err = parseOptionalTime(escalatedAt); err != nil {
		return domain.HostWait{}, err
	}
	return wait, nil
}

// Escalate marks the wait as escalated, only while it is still the same request.
func (h *HostWait) Escalate(ctx context.Context, wait domain.HostWait, now time.Time) error {
	_, err := h.db.ExecContext(ctx, `UPDATE host_wait SET escalated_at = ? WHERE issue_key = ? AND created_at = ?`,
		formatTime(now), wait.IssueKey, formatTime(wait.CreatedAt))
	if err != nil {
		return fmt.Errorf("cannot mark the host wait of run %s as escalated: %w", wait.IssueKey, err)
	}
	return nil
}

func (h *HostWait) End(ctx context.Context, key domain.IssueKey) error {
	if _, err := h.db.ExecContext(ctx, `DELETE FROM host_wait WHERE issue_key = ?`, key); err != nil {
		return fmt.Errorf("cannot end the host wait of run %s: %w", key, err)
	}
	return nil
}
