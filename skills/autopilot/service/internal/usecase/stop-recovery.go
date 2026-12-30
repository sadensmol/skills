package usecase

import (
	"context"
	"syscall"

	"github.com/sadensmol/autopilot/internal/domain"
)

type IProcessControl interface {
	FreezeCandidates(ctx context.Context, dir string, otherRunDirs []string) ([]domain.ProcessStatus, error)
	InspectInstance(ctx context.Context, identity domain.ProcessIdentity) (domain.ProcessStatus, bool, error)
	SignalInstance(ctx context.Context, identity domain.ProcessIdentity, sig syscall.Signal) (bool, error)
}

type IStopJournal interface {
	RunsWithStops(ctx context.Context) ([]domain.IssueKey, error)
	LoadStops(ctx context.Context, key domain.IssueKey) ([]domain.ProcessIdentity, error)
	SaveStops(ctx context.Context, key domain.IssueKey, identities []domain.ProcessIdentity) error
}

func (w *ResourceWatch) RecoverStopped(context.Context) error {
	return nil
}

func (w *ResourceWatch) RepairStopped(context.Context, domain.IssueKey) (bool, error) {
	return false, nil
}
