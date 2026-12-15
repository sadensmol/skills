package domain

import "fmt"

// Resources is one sample of the device. MemTotal is zero where the memory cannot be read, and the memory then
// counts as free.
type Resources struct {
	MemTotal     uint64
	MemAvailable uint64
	// Load1 is the one-minute load average.
	Load1 float64
	CPUs  int
}

func (r Resources) MemoryFreePercent() float64 {
	if r.MemTotal == 0 {
		return 100
	}
	return float64(r.MemAvailable) * 100 / float64(r.MemTotal)
}

func (r Resources) LoadPerCPU() float64 {
	if r.CPUs <= 0 {
		return 0
	}
	return r.Load1 / float64(r.CPUs)
}

func (r Resources) String() string {
	return fmt.Sprintf("%.0f%% of memory free, load %.1f per CPU", r.MemoryFreePercent(), r.LoadPerCPU())
}

// Pressure is how short of resources the device is.
type Pressure int

const (
	// PressureCalm leaves room for one more run to go on.
	PressureCalm Pressure = iota
	// PressureMid is between the limits: nothing pauses and nothing goes on.
	PressureMid
	// PressureHigh pauses one more run at its next step.
	PressureHigh
	// PressureCritical freezes one more run at once.
	PressureCritical
)

// ResourceLimits are the limits of the resource watch. The resume limits sit below the pause limits, so a run that
// goes on does not push the device straight back over them.
type ResourceLimits struct {
	MemoryCriticalPercent float64
	MemoryHighPercent     float64
	MemoryResumePercent   float64
	LoadHigh              float64
	LoadResume            float64
}

func (l ResourceLimits) Pressure(r Resources) Pressure {
	mem, load := r.MemoryFreePercent(), r.LoadPerCPU()
	switch {
	case mem < l.MemoryCriticalPercent:
		return PressureCritical
	case mem < l.MemoryHighPercent || load > l.LoadHigh:
		return PressureHigh
	case mem >= l.MemoryResumePercent && load <= l.LoadResume:
		return PressureCalm
	default:
		return PressureMid
	}
}

// MemoryKind names a measured memory figure of a repo.
type MemoryKind int

const (
	// MemoryQA includes agents under the run folder, not just test executables.
	MemoryQA MemoryKind = iota
	// MemoryTest retains the legacy mixed host-memory budget as a conservative fallback.
	MemoryTest
	MemoryTestStartup
	MemoryTestRuntime
)

func (k MemoryKind) String() string {
	switch k {
	case MemoryQA:
		return "QA"
	case MemoryTest:
		return "test"
	case MemoryTestStartup:
		return "test startup PSS"
	case MemoryTestRuntime:
		return "test runtime PSS"
	}
	return "unknown memory"
}
