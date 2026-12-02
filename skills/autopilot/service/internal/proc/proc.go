// Package proc reads the resources of the device and stops and continues the processes of a run.
package proc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/sadensmol/autopilot/internal/domain"
)

// System reads /proc on Linux. On macOS it reads the load with sysctl, the cwd of the processes with lsof, and
// no memory.
type System struct{}

func New() *System {
	return &System{}
}

func (s *System) Sample(ctx context.Context) (domain.Resources, error) {
	r := domain.Resources{CPUs: runtime.NumCPU()}
	if runtime.GOOS != "linux" {
		out, err := exec.CommandContext(ctx, "sysctl", "-n", "vm.loadavg").Output()
		if err != nil {
			return domain.Resources{}, fmt.Errorf("cannot read the load: %w", err)
		}
		// the output is "{ 1.20 1.10 1.00 }"
		fields := strings.Fields(strings.Trim(strings.TrimSpace(string(out)), "{}"))
		if len(fields) == 0 {
			return domain.Resources{}, fmt.Errorf("cannot parse the load %q", out)
		}
		if r.Load1, err = strconv.ParseFloat(fields[0], 64); err != nil {
			return domain.Resources{}, fmt.Errorf("cannot parse the load %q: %w", out, err)
		}
		return r, nil
	}
	loadavg, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return domain.Resources{}, fmt.Errorf("cannot read /proc/loadavg: %w", err)
	}
	fields := strings.Fields(string(loadavg))
	if len(fields) == 0 {
		return domain.Resources{}, fmt.Errorf("cannot parse /proc/loadavg %q", loadavg)
	}
	if r.Load1, err = strconv.ParseFloat(fields[0], 64); err != nil {
		return domain.Resources{}, fmt.Errorf("cannot parse /proc/loadavg %q: %w", loadavg, err)
	}
	meminfo, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return domain.Resources{}, fmt.Errorf("cannot read /proc/meminfo: %w", err)
	}
	sc := bufio.NewScanner(bytes.NewReader(meminfo))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		var target *uint64
		switch fields[0] {
		case "MemTotal:":
			target = &r.MemTotal
		case "MemAvailable:":
			target = &r.MemAvailable
		default:
			continue
		}
		kib, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return domain.Resources{}, fmt.Errorf("cannot parse %s %q: %w", fields[0], fields[1], err)
		}
		*target = kib << 10
	}
	return r, nil
}

// Under lists the processes whose working folder is dir or inside it, with all their descendants. The service
// itself and its ancestors are never listed.
func (s *System) Under(ctx context.Context, dir string) ([]int, error) {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	parents, err := parentsOf(ctx)
	if err != nil {
		return nil, err
	}
	cwds, err := cwdsOf(ctx, parents)
	if err != nil {
		return nil, err
	}
	children := map[int][]int{}
	for pid, ppid := range parents {
		children[ppid] = append(children[ppid], pid)
	}
	spared := map[int]bool{}
	for pid := os.Getpid(); pid > 1 && !spared[pid]; pid = parents[pid] {
		spared[pid] = true
	}
	found := map[int]bool{}
	var walk func(pid int)
	walk = func(pid int) {
		if found[pid] || spared[pid] {
			return
		}
		found[pid] = true
		for _, child := range children[pid] {
			walk(child)
		}
	}
	for pid, cwd := range cwds {
		if cwd == dir || strings.HasPrefix(cwd, dir+string(filepath.Separator)) {
			walk(pid)
		}
	}
	pids := make([]int, 0, len(found))
	for pid := range found {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids, nil
}

// Stop sends SIGSTOP to each process; a process that is gone is skipped.
func (s *System) Stop(pids []int) error {
	return signal(pids, syscall.SIGSTOP)
}

// Continue sends SIGCONT to each process; a process that is gone is skipped.
func (s *System) Continue(pids []int) error {
	return signal(pids, syscall.SIGCONT)
}

func signal(pids []int, sig syscall.Signal) error {
	for _, pid := range pids {
		if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("cannot send %s to process %d: %w", sig, pid, err)
		}
	}
	return nil
}

// parentsOf maps every process to its parent.
func parentsOf(ctx context.Context) (map[int]int, error) {
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot list the processes: %w", err)
	}
	parents := map[int]int{}
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			continue
		}
		parents[pid] = ppid
	}
	return parents, nil
}

// cwdsOf maps each process to its working folder; a process whose folder cannot be read is left out.
func cwdsOf(ctx context.Context, parents map[int]int) (map[int]string, error) {
	cwds := map[int]string{}
	if runtime.GOOS == "linux" {
		for pid := range parents {
			cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
			if err != nil {
				continue
			}
			// the worktree of an ended run may be gone already
			cwds[pid] = strings.TrimSuffix(cwd, " (deleted)")
		}
		return cwds, nil
	}
	// lsof exits 1 when it cannot read some processes; its output still holds the rest
	out, err := exec.CommandContext(ctx, "lsof", "-n", "-P", "-d", "cwd", "-F", "pn").Output()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return nil, fmt.Errorf("cannot list the working folders: %w", err)
	}
	pid := 0
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			n, err := strconv.Atoi(line[1:])
			if err != nil {
				n = 0
			}
			pid = n
		case 'n':
			if pid != 0 {
				cwds[pid] = line[1:]
			}
		}
	}
	return cwds, nil
}
