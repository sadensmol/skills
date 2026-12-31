package tests

import (
	"context"
	"os"
	"syscall"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/proc"
)

type fakeStopScope map[int]proc.ProcessInfo

func (p fakeStopScope) List(context.Context) ([]proc.ProcessInfo, error) {
	all := make([]proc.ProcessInfo, 0, len(p))
	for _, process := range p {
		all = append(all, process)
	}
	return all, nil
}

func (p fakeStopScope) Inspect(_ context.Context, pid int) (proc.ProcessInfo, error) {
	if process, ok := p[pid]; ok {
		return process, nil
	}
	return proc.ProcessInfo{}, os.ErrNotExist
}

type fakeStopScopeHandle func(syscall.Signal) error

func (h fakeStopScopeHandle) Signal(sig syscall.Signal) error { return h(sig) }

func (h fakeStopScopeHandle) Close() error { return nil }

type failingStopDiscovery struct {
	*stopTestMachine
	dir string
	err error
}

func (m *failingStopDiscovery) FreezeCandidates(ctx context.Context, dir string, otherDirs []string) ([]domain.ProcessStatus, error) {
	if dir == m.dir && m.err != nil {
		return nil, m.err
	}
	return m.stopTestMachine.FreezeCandidates(ctx, dir, otherDirs)
}
