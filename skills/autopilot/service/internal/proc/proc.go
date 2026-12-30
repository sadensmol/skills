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
	"time"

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

// WorksIn reports whether pid, or one of its ancestors up to its first harness process (Claude Code, OpenCode,
// Antigravity), has its working folder at dir or inside it. Above that process only harness processes count: a
// terminal host above a session never does, and a copy named like a harness never hides the session above it. A pid
// whose chain passes no harness process gives an error: its lineage is unknown.
func (s *System) WorksIn(ctx context.Context, pid int, dir string) (bool, error) {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	parents, err := parentsOf(ctx)
	if err != nil {
		return false, err
	}
	if _, found := parents[pid]; !found {
		return false, fmt.Errorf("cannot find process %d", pid)
	}
	var chain []int
	members := map[int]int{}
	for p := pid; p > 1; p = parents[p] {
		if _, seen := members[p]; seen {
			break
		}
		members[p] = parents[p]
		chain = append(chain, p)
	}
	cwds, err := cwdsOf(ctx, members)
	if err != nil {
		return false, err
	}
	if _, read := cwds[pid]; !read {
		return false, fmt.Errorf("cannot read the working folder of process %d", pid)
	}
	inSession := false
	for _, p := range chain {
		harness := harnessProgram(ctx, p)
		if inSession && !harness {
			continue
		}
		cwd, read := cwds[p]
		if !read && harness {
			return false, fmt.Errorf("cannot read the working folder of harness process %d", p)
		}
		if read && (cwd == dir || strings.HasPrefix(cwd, dir+string(filepath.Separator))) {
			return true, nil
		}
		inSession = inSession || harness
	}
	if !inSession {
		return false, fmt.Errorf("process %d has no Claude Code, OpenCode or Antigravity session among its parents", pid)
	}
	return false, nil
}

// harnessProgram reports whether pid runs a harness session: Claude Code, OpenCode or Antigravity.
func harnessProgram(ctx context.Context, pid int) bool {
	var name string
	if runtime.GOOS == "linux" {
		comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		if err != nil {
			return false
		}
		name = strings.TrimSpace(string(comm))
	} else {
		out, err := exec.CommandContext(ctx, "ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return false
		}
		name = filepath.Base(strings.TrimSpace(string(out)))
	}
	switch name {
	case "claude", "opencode", "agy":
		return true
	}
	return false
}

// Under lists the processes whose working folder is dir or inside it, with all their descendants. The service
// itself and its ancestors are never listed.
func (s *System) Under(ctx context.Context, dir string) ([]int, error) {
	found, _, err := under(ctx, dir)
	if err != nil {
		return nil, err
	}
	return sortedKeys(found, func(int) bool { return true }), nil
}

// Tools lists the processes of Under that run detached from any session: each tree whose root the system adopted,
// such as a model server that a test started in the background. Other sessions may still use such a tool.
func (s *System) Tools(ctx context.Context, dir string) ([]int, error) {
	found, parents, err := under(ctx, dir)
	if err != nil {
		return nil, err
	}
	rootOf := func(pid int) int {
		for found[parents[pid]] {
			pid = parents[pid]
		}
		return pid
	}
	sessions := map[int]bool{}
	for pid := range found {
		if sessionProgram(pid) {
			sessions[rootOf(pid)] = true
		}
	}
	return sortedKeys(found, func(pid int) bool {
		root := rootOf(pid)
		return !sessions[root] && adopter(parents[root])
	}), nil
}

func (s *System) Execution(ctx context.Context, dir string) ([]int, error) {
	found, parents, err := under(ctx, dir)
	if err != nil { return nil, fmt.Errorf("cannot find local execution: %w", err) }
	session := map[int]bool{}
	for pid := range found {
		idleWaiter := false
		if command, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
			args := strings.Split(strings.TrimRight(string(command), "\x00"), "\x00")
			idleWaiter = len(args) >= 3 && filepath.Base(args[0]) == "autopilot" &&
				(args[1] == "inbox" && args[2] == "wait" || args[1] == "item" && args[2] == "view")
		}
		if !sessionProgram(pid) && !idleWaiter { continue }
		for ancestor := pid; found[ancestor] && !session[ancestor]; ancestor = parents[ancestor] {
			session[ancestor] = true
		}
	}
	return sortedKeys(found, func(pid int) bool { return !session[pid] }), nil
}

// a terminal host such as zmx also hangs under the user's systemd, so a tree that holds the
// session's own program is the run session, never a tool
func sessionProgram(pid int) bool {
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return false
	}
	switch strings.TrimSpace(string(comm)) {
	case "zmx", "claude", "opencode", "agy":
		return true
	}
	return false
}

// adopter reports whether pid adopts orphans: init, or a service manager that is a child subreaper.
func adopter(pid int) bool {
	if pid <= 1 {
		return true
	}
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	return err == nil && strings.TrimSpace(string(comm)) == "systemd"
}

func under(ctx context.Context, dir string) (map[int]bool, map[int]int, error) {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	parents, err := parentsOf(ctx)
	if err != nil {
		return nil, nil, err
	}
	cwds, err := cwdsOf(ctx, parents)
	if err != nil {
		return nil, nil, err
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
	return found, parents, nil
}

func sortedKeys(found map[int]bool, keep func(pid int) bool) []int {
	pids := make([]int, 0, len(found))
	for pid := range found {
		if keep(pid) {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)
	return pids
}

// Stop sends SIGSTOP to each process; a process that is gone is skipped.
func (s *System) Stop(pids []int) error {
	return signal(pids, syscall.SIGSTOP)
}

// Continue sends SIGCONT to each process; a process that is gone is skipped.
func (s *System) Continue(pids []int) error {
	return signal(pids, syscall.SIGCONT)
}

// proportional resident pages count once; unreadable live processes must not look like zero memory.
func (s *System) Memory(_ context.Context, pids []int) (uint64, error) {
	if runtime.GOOS != "linux" {
		return 0, errors.New("PSS measurement requires Linux /proc")
	}
	var total uint64
	seen := map[int]bool{}
	for _, pid := range pids {
		if seen[pid] {
			continue
		}
		seen[pid] = true
		kib, ok, err := pssOf(pid)
		if err != nil {
			return 0, err
		}
		if ok {
			total += kib << 10
		}
	}
	return total, nil
}

// CPUTimes maps each live process to the user and system time that it and its reaped children used so far; a
// process that is gone is left out. Off Linux the map is empty.
func (s *System) CPUTimes(_ context.Context, pids []int) (map[int]time.Duration, error) {
	times := map[int]time.Duration{}
	if runtime.GOOS != "linux" {
		return times, nil
	}
	for _, pid := range pids {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			return nil, fmt.Errorf("cannot read the cpu time of process %d: %w", pid, err)
		}
		rest := string(data)
		if i := strings.LastIndexByte(rest, ')'); i >= 0 {
			rest = rest[i+1:]
		}
		fields := strings.Fields(rest)
		// utime, stime, cutime and cstime are fields 14 to 17 of the line, 12 to 15 after the name
		if len(fields) < 15 {
			continue
		}
		var ticks uint64
		for _, f := range fields[11:15] {
			n, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("cannot parse the cpu time %q of process %d: %w", f, pid, err)
			}
			ticks += n
		}
		times[pid] = time.Duration(ticks) * (time.Second / 100)
	}
	return times, nil
}

// CPUTime sums the user and system time that the processes used so far; a process that is gone is skipped. Off
// Linux it is zero.
func (s *System) CPUTime(_ context.Context, pids []int) (time.Duration, error) {
	if runtime.GOOS != "linux" {
		return 0, nil
	}
	var ticks uint64
	for _, pid := range pids {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			return 0, fmt.Errorf("cannot read the cpu time of process %d: %w", pid, err)
		}
		// the program name in parentheses may hold spaces: the fields after it are counted from its end
		rest := string(data)
		if i := strings.LastIndexByte(rest, ')'); i >= 0 {
			rest = rest[i+1:]
		}
		fields := strings.Fields(rest)
		// utime and stime are fields 14 and 15 of the line, 12 and 13 after the name
		if len(fields) < 13 {
			continue
		}
		for _, f := range fields[11:13] {
			n, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("cannot parse the cpu time %q of process %d: %w", f, pid, err)
			}
			ticks += n
		}
	}
	// the kernel counts in USER_HZ, 100 a second on Linux
	return time.Duration(ticks) * (time.Second / 100), nil
}

// pssOf reads the Pss of a process in KiB from /proc/<pid>/smaps_rollup; ok is false when the process is gone.
func pssOf(pid int) (uint64, bool, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("cannot read the memory of process %d: %w", pid, err)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "Pss:" {
			continue
		}
		kib, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("cannot parse the Pss %q of process %d: %w", fields[1], pid, err)
		}
		return kib, true, nil
	}
	return 0, false, fmt.Errorf("Pss is missing for process %d", pid)
}

// Kill sends SIGKILL to each process; a process that is gone is skipped.
func (s *System) Kill(pids []int) error {
	return signal(pids, syscall.SIGKILL)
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
