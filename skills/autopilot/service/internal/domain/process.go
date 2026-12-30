package domain

type ProcessIdentity struct {
	PID          int
	StartTicks   uint64
	BootID       string
	PIDNamespace uint64
}

type ProcessStatus struct {
	Identity    ProcessIdentity
	State       byte
	StopPending bool
}
