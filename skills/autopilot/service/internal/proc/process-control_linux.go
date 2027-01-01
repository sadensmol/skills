package proc

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/sadensmol/autopilot/internal/domain"
)

type procInspector struct {
	root string
	uid  int
}

func NewSystemProcessControl() *ProcessControl {
	uid := os.Geteuid()
	pidfds := pidfdOps{open: unix.PidfdOpen, sendSignal: unix.PidfdSendSignal, close: unix.Close}
	return NewProcessControl(ProcessControlData{
		Inspector: procInspector{root: "/proc", uid: uid}, OpenHandle: pidfds.openHandle,
		ServicePID: os.Getpid(), EffectiveUID: uid,
	})
}

type pidfdOps struct {
	open       func(pid, flags int) (int, error)
	sendSignal func(fd int, sig syscall.Signal, info *unix.Siginfo, flags int) error
	close      func(fd int) error
}

type pidHandle struct {
	fd  int
	ops pidfdOps
}

func (ops pidfdOps) openHandle(pid int) (IProcessHandle, error) {
	fd, err := ops.open(pid, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot acquire pidfd: %w", err)
	}
	return pidHandle{fd: fd, ops: ops}, nil
}

func (h pidHandle) Signal(sig syscall.Signal) error {
	return h.ops.sendSignal(h.fd, sig, nil, 0)
}

func (h pidHandle) Close() error {
	return h.ops.close(h.fd)
}

func (i procInspector) List(ctx context.Context) ([]ProcessInfo, error) {
	scope, err := i.readProcessScope()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(i.root)
	if err != nil {
		return nil, fmt.Errorf("cannot list procfs: %w", err)
	}
	var result []ProcessInfo
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}
		p, err := i.read(pid, scope, true)
		if err == nil && p.EffectiveUID == i.uid && p.Status.Identity.PIDNamespace == scope.namespace {
			result = append(result, p)
		}
	}
	return result, nil
}

func (i procInspector) Inspect(ctx context.Context, pid int) (ProcessInfo, error) {
	if err := ctx.Err(); err != nil {
		return ProcessInfo{}, err
	}
	scope, err := i.readProcessScope()
	if err != nil {
		return ProcessInfo{}, err
	}
	return i.read(pid, scope, false)
}

type processScope struct {
	bootID    string
	namespace uint64
}

func (i procInspector) readProcessScope() (processScope, error) {
	self, err := os.Readlink(filepath.Join(i.root, "self"))
	if err != nil {
		return processScope{}, fmt.Errorf("cannot identify the procfs PID view: %w", err)
	}
	if self != strconv.Itoa(os.Getpid()) {
		return processScope{}, fmt.Errorf("procfs and pidfd use different PID views")
	}
	status, err := os.ReadFile(filepath.Join(i.root, "self", "status"))
	if err != nil {
		return processScope{}, fmt.Errorf("cannot verify the local PID view: %w", err)
	}
	localView := false
	for line := range strings.SplitSeq(string(status), "\n") {
		if value, ok := strings.CutPrefix(line, "NSpid:"); ok {
			pids := strings.Fields(value)
			localView = len(pids) == 1 && pids[0] == self
			break
		}
	}
	if !localView {
		return processScope{}, fmt.Errorf("procfs does not expose the local PID namespace")
	}
	raw, err := os.ReadFile(filepath.Join(i.root, "sys", "kernel", "random", "boot_id"))
	if err != nil {
		return processScope{}, fmt.Errorf("cannot read boot identity: %w", err)
	}
	var ns unix.Stat_t
	if err := unix.Stat(filepath.Join(i.root, "self", "ns", "pid"), &ns); err != nil {
		return processScope{}, fmt.Errorf("cannot read the local PID namespace: %w", err)
	}
	return processScope{bootID: strings.TrimSpace(string(raw)), namespace: ns.Ino}, nil
}

func (i procInspector) read(pid int, scope processScope, localUIDOnly bool) (ProcessInfo, error) {
	dir, err := os.Open(filepath.Join(i.root, strconv.Itoa(pid)))
	if err != nil {
		return ProcessInfo{}, fmt.Errorf("cannot open procfs entry: %w", err)
	}
	defer dir.Close() //nolint:errcheck // read-only procfs descriptor
	// an open procfs directory prevents mixing metadata from two processes that reused a PID.
	// the descriptor belongs to the reader, not to the procfs tree being inspected.
	path := fmt.Sprintf("/proc/self/fd/%d", dir.Fd())
	raw, err := os.ReadFile(fmt.Sprintf("%s/status", path))
	if err != nil {
		return ProcessInfo{}, fmt.Errorf("cannot read process status: %w", err)
	}
	p := ProcessInfo{EffectiveUID: -1}
	for line := range strings.SplitSeq(string(raw), "\n") {
		key, value, _ := strings.Cut(line, ":")
		switch key {
		case "Uid":
			uids := strings.Fields(value)
			if len(uids) >= 2 {
				p.EffectiveUID, err = strconv.Atoi(uids[1])
				if err != nil {
					return ProcessInfo{}, fmt.Errorf("cannot parse process UID: %w", err)
				}
			}
		case "SigPnd", "ShdPnd":
			pending, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			if err != nil {
				return ProcessInfo{}, fmt.Errorf("cannot parse pending process signals: %w", err)
			}
			p.Status.StopPending = p.Status.StopPending || pending&(1<<(unix.SIGSTOP-1)) != 0
		}
	}
	if p.EffectiveUID < 0 {
		return ProcessInfo{}, fmt.Errorf("missing effective UID for process %d", pid)
	}
	if localUIDOnly && p.EffectiveUID != i.uid {
		return p, nil
	}
	raw, err = os.ReadFile(fmt.Sprintf("%s/stat", path))
	if err != nil {
		return ProcessInfo{}, fmt.Errorf("cannot read process statistics: %w", err)
	}
	stat := string(raw)
	open, close := strings.IndexByte(stat, '('), strings.LastIndexByte(stat, ')')
	if open < 0 || close <= open {
		return ProcessInfo{}, fmt.Errorf("invalid process statistics for %d", pid)
	}
	fields := strings.Fields(stat[close+1:])
	if len(fields) < 20 || len(fields[0]) != 1 {
		return ProcessInfo{}, fmt.Errorf("incomplete process statistics for %d", pid)
	}
	p.Name = stat[open+1 : close]
	p.Status.State = fields[0][0]
	p.ParentPID, err = strconv.Atoi(fields[1])
	if err != nil {
		return ProcessInfo{}, fmt.Errorf("cannot parse parent PID: %w", err)
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return ProcessInfo{}, fmt.Errorf("cannot parse process start time: %w", err)
	}
	if p.Status.State == 'Z' || p.Status.State == 'X' {
		return p, nil
	}
	var ns unix.Stat_t
	if err := unix.Stat(fmt.Sprintf("%s/ns/pid", path), &ns); err != nil {
		return ProcessInfo{}, fmt.Errorf("cannot read the process PID namespace: %w", err)
	}
	p.Status.Identity = domain.ProcessIdentity{PID: pid, StartTicks: ticks, BootID: scope.bootID, PIDNamespace: ns.Ino}
	// recorded stops can outlive their working directory, but discovery requires a readable one.
	p.WorkingDir, _ = os.Readlink(fmt.Sprintf("%s/cwd", path))
	p.Executable, _ = os.Readlink(fmt.Sprintf("%s/exe", path))
	p.Executable = strings.TrimSuffix(p.Executable, " (deleted)")
	raw, err = os.ReadFile(fmt.Sprintf("%s/cmdline", path))
	if err != nil {
		return ProcessInfo{}, fmt.Errorf("cannot read the process command name: %w", err)
	}
	if len(raw) == 0 {
		return ProcessInfo{}, fmt.Errorf("process %d has no readable command name", pid)
	}
	p.Args = strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	return p, nil
}
