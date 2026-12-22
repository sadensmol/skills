package repository

import (
	"context"
	"database/sql"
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
	return nil
}

func (h *HostWait) FindOpen(ctx context.Context, key domain.IssueKey) (domain.HostWait, error) {
	return domain.HostWait{}, nil
}

// Escalate marks the wait as escalated, only while it is still the same request.
func (h *HostWait) Escalate(ctx context.Context, wait domain.HostWait, now time.Time) error {
	return nil
}

func (h *HostWait) End(ctx context.Context, key domain.IssueKey) error {
	return nil
}
