package proc_test

type trackedProcessHandle struct {
	fakeProcessHandle
	closes int
}

func (h *trackedProcessHandle) Close() error {
	h.closes++
	return nil
}
