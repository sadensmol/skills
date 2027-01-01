package domain

type ProcessIdentity struct {
	PID          int    `json:"pid"`
	StartTicks   uint64 `json:"start_ticks"`
	BootID       string `json:"boot_id"`
	PIDNamespace uint64 `json:"pid_namespace"`
}

func (id ProcessIdentity) Valid() bool {
	return id.PID > 1 && id.StartTicks > 0 && id.BootID != "" && id.PIDNamespace > 0
}

type ProcessStatus struct {
	Identity    ProcessIdentity
	State       byte
	StopPending bool
}
