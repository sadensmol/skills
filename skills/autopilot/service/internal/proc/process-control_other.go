//go:build !linux

package proc

func NewSystemProcessControl() *ProcessControl {
	return NewProcessControl(ProcessControlData{})
}
