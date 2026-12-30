package proc

import (
	"context"
	"syscall"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ProcessInfo struct {
	Status       domain.ProcessStatus
	ParentPID    int
	EffectiveUID int
	WorkingDir   string
	Name         string
	Executable   string
	Args         []string
}

type IProcessInspector interface {
	List(ctx context.Context) ([]ProcessInfo, error)
	Inspect(ctx context.Context, pid int) (ProcessInfo, error)
}

type IProcessHandle interface {
	Signal(sig syscall.Signal) error
	Close() error
}

type ProcessControlData struct {
	Inspector    IProcessInspector
	OpenHandle   func(pid int) (IProcessHandle, error)
	ServicePID   int
	EffectiveUID int
}

type ProcessControl struct{}

func NewProcessControl(ProcessControlData) *ProcessControl {
	return &ProcessControl{}
}

func (c *ProcessControl) FreezeCandidates(context.Context, string, []string) ([]domain.ProcessStatus, error) {
	return []domain.ProcessStatus{}, nil
}

func (c *ProcessControl) InspectInstance(context.Context, domain.ProcessIdentity) (domain.ProcessStatus, bool, error) {
	return domain.ProcessStatus{}, false, nil
}

func (c *ProcessControl) SignalInstance(context.Context, domain.ProcessIdentity, syscall.Signal) (bool, error) {
	return false, nil
}
