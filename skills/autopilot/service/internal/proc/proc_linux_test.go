//go:build linux

package proc_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/proc"
)

func TestCPUTimesLeaveOutAGoneProcess(t *testing.T) {
	t.Parallel()
	sys := proc.New()
	own, err := sys.CPUTime(t.Context(), []int{os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}

	times, err := sys.CPUTimes(t.Context(), []int{os.Getpid(), 1 << 30})

	if err != nil {
		t.Fatalf("a gone process must be skipped: %v", err)
	}
	if _, ok := times[1<<30]; ok {
		t.Fatalf("times = %v, want no entry for the gone process", times)
	}
	if used, ok := times[os.Getpid()]; !ok || used < own {
		t.Fatalf("times = %v, want this process with at least %s", times, own)
	}
}

func TestExecutionProtectsForegroundCommandsAcrossHarnesses(t *testing.T) {
	// a foreground test is not a detached tool and still prevents a priority kill.
	for _, harness := range []string{"claude", "opencode", "agy"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			program := filepath.Join(t.TempDir(), harness)
			if out, err := exec.Command("cp", "/bin/sh", program).CombinedOutput(); err != nil {
				t.Fatalf("cannot copy the session helper: %v: %s", err, out)
			}
			agent := exec.Command(program, "-c", "sleep 60 & echo $!; wait")
			agent.Dir = dir
			output, err := agent.StdoutPipe()
			if err != nil { t.Fatal(err) }
			if err := agent.Start(); err != nil { t.Fatal(err) }
			defer func() {
				if err := agent.Process.Kill(); err != nil { t.Logf("session helper: %v", err) }
				if err := agent.Wait(); err != nil { t.Logf("session helper exited: %v", err) }
			}()
			line, err := bufio.NewReader(output).ReadString('\n')
			if err != nil { t.Fatal(err) }
			child, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil { t.Fatal(err) }
			defer func() {
				if err := proc.New().Kill([]int{child}); err != nil { t.Errorf("cannot stop foreground helper: %v", err) }
			}()
			execution, err := proc.New().Execution(t.Context(), dir)
			if err != nil { t.Fatal(err) }
			if !slices.Contains(execution, child) || slices.Contains(execution, agent.Process.Pid) {
				t.Fatalf("execution = %v, want child %d without session %d", execution, child, agent.Process.Pid)
			}
			tools, err := proc.New().Tools(t.Context(), dir)
			if err != nil { t.Fatal(err) }
			if slices.Contains(tools, child) { t.Fatal("foreground command unexpectedly classified as a detached tool") }
		})
	}
}

func TestExecutionLeavesOutTheItemViewerOfATerminalHost(t *testing.T) {
	// fails when a sidebar item viewer counts as the run's local execution and keeps an idle run on the QA lane
	t.Parallel()
	dir := t.TempDir()
	bin := t.TempDir()
	for name, from := range map[string]string{"zmx": "/bin/sh", "autopilot": "/bin/sh"} {
		if out, err := exec.Command("cp", from, filepath.Join(bin, name)).CombinedOutput(); err != nil {
			t.Fatalf("cannot copy %s: %v: %s", name, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "item"), []byte("read line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	host := exec.Command(filepath.Join(bin, "zmx"), "-c", fmt.Sprintf("%s item view %s red-1; true", filepath.Join(bin, "autopilot"), dir))
	host.Dir = dir
	input, err := host.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		all, err := proc.New().Under(context.Background(), dir)
		if err != nil {
			t.Logf("cannot list the test host: %v", err)
		}
		if err := proc.New().Kill(all); err != nil {
			t.Logf("cannot kill the test host: %v", err)
		}
		if err := input.Close(); err != nil {
			t.Logf("cannot close the test host input: %v", err)
		}
		if err := host.Wait(); err != nil {
			t.Logf("test host exited: %v", err)
		}
	})
	sys := proc.New()
	deadline := time.Now().Add(5 * time.Second)
	for {
		all, err := sys.Under(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(all) >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	execution, err := sys.Execution(context.Background(), dir)

	if err != nil {
		t.Fatal(err)
	}
	if len(execution) != 0 {
		t.Fatalf("execution = %v, want none: an item viewer is no local execution", execution)
	}
}

func TestToolsLeavesASessionUnderADetachedTerminalHost(t *testing.T) {
	dir := t.TempDir()
	host := fmt.Sprintf("%s/zmx", t.TempDir())
	if out, err := exec.Command("cp", "/bin/sleep", host).CombinedOutput(); err != nil {
		t.Fatalf("cannot copy sleep: %v: %s", err, out)
	}
	out, err := exec.Command("sh", "-c", fmt.Sprintf("cd %s && %s 61 >/dev/null 2>&1 & echo $!", dir, host)).Output()
	if err != nil {
		t.Fatal(err)
	}
	session, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := proc.New().Kill([]int{session}); err != nil {
			t.Logf("cannot kill the test host: %v", err)
		}
	})
	sys := proc.New()
	deadline := time.Now().Add(5 * time.Second)
	for {
		all, err := sys.Under(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(all, session) || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	tools, err := sys.Tools(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(tools) != 0 {
		t.Fatalf("tools = %v, want none: the tree of a terminal host is a session", tools)
	}
}

type freezeObservations map[int]proc.ProcessInfo

func (o freezeObservations) List(context.Context) ([]proc.ProcessInfo, error) {
	all := make([]proc.ProcessInfo, 0, len(o))
	for _, candidate := range o {
		all = append(all, candidate)
	}
	return all, nil
}

func (o freezeObservations) Inspect(_ context.Context, pid int) (proc.ProcessInfo, error) {
	if candidate, ok := o[pid]; ok {
		return candidate, nil
	}
	return proc.ProcessInfo{}, os.ErrNotExist
}

const freezeTestUID = 1200

func fakeFreezeProcess(pid, parent int, name, dir string) proc.ProcessInfo {
	return proc.ProcessInfo{
		Status: domain.ProcessStatus{
			Identity: domain.ProcessIdentity{PID: pid, StartTicks: uint64(pid) * 20, BootID: "boot-a", PIDNamespace: 7},
			State: 'S',
		},
		ParentPID: parent, EffectiveUID: freezeTestUID, WorkingDir: dir,
		Name: name, Executable: filepath.Join("/usr/bin", name), Args: []string{name},
	}
}

func TestFreezeCandidatesFollowOwnedExecutionOutsideItsWorktree(t *testing.T) {
	t.Parallel()
	const own = "/runs/ABC-1"
	agent := fakeFreezeProcess(10, 1, "opencode", own)
	command := fakeFreezeProcess(11, 10, "go", own)
	child := fakeFreezeProcess(12, 11, "compile", "/cache/build")
	control := proc.NewProcessControl(proc.ProcessControlData{
		Inspector: freezeObservations{10: agent, 11: command, 12: child}, EffectiveUID: freezeTestUID,
	})

	got, err := control.FreezeCandidates(t.Context(), own, nil)

	require.NoError(t, err)
	require.ElementsMatch(t, []domain.ProcessStatus{command.Status, child.Status}, got)
}

func TestFreezeCandidatesRejectProtectedAndAmbiguousProcesses(t *testing.T) {
	t.Parallel()
	const own, sibling, servicePID = "/runs/ABC-1", "/runs/ABC-10", 20
	observations := freezeObservations{
		1:  fakeFreezeProcess(1, 0, "init", "/"),
		19: fakeFreezeProcess(19, 1, "sh", own),
		servicePID: fakeFreezeProcess(servicePID, 19, "autopilot", own),
		21: fakeFreezeProcess(21, 1, "claude", own),
		22: fakeFreezeProcess(22, 1, "opencode", own),
		23: fakeFreezeProcess(23, 1, "agy", own),
		24: fakeFreezeProcess(24, 22, "opencode-pty", own),
		25: fakeFreezeProcess(25, 1, "zmx", own),
		26: fakeFreezeProcess(26, 1, "opencode", sibling),
		27: fakeFreezeProcess(27, 26, "python", own),
		28: fakeFreezeProcess(28, 22, "go", sibling),
		29: fakeFreezeProcess(29, 1, "python", own),
		30: fakeFreezeProcess(30, 22, "gotestsum", own),
		32: fakeFreezeProcess(32, 999, "python", own),
	}
	waiter := fakeFreezeProcess(31, 23, "autopilot", own)
	waiter.Args = []string{"autopilot", "inbox", "wait", "--run", "ABC-1"}
	observations[31] = waiter
	foreign := fakeFreezeProcess(33, 22, "go", own)
	foreign.EffectiveUID++
	observations[33] = foreign
	control := proc.NewProcessControl(proc.ProcessControlData{
		Inspector: observations, ServicePID: servicePID, EffectiveUID: freezeTestUID,
	})

	got, err := control.FreezeCandidates(t.Context(), own, []string{sibling})

	require.NoError(t, err)
	require.Equal(t, []domain.ProcessStatus{observations[30].Status}, got)
}

type fakeProcessHandle struct {
	instance     domain.ProcessIdentity
	exitOnSignal func()
	signals      map[domain.ProcessIdentity][]syscall.Signal
}

func (h *fakeProcessHandle) Signal(signal syscall.Signal) error {
	if h.exitOnSignal != nil {
		h.exitOnSignal()
		return syscall.ESRCH
	}
	h.signals[h.instance] = append(h.signals[h.instance], signal)
	return nil
}

func (h *fakeProcessHandle) Close() error { return nil }

func TestSignalInstanceSendsToTheMatchingHandle(t *testing.T) {
	t.Parallel()
	command := fakeFreezeProcess(41, 1, "go", "/runs/ABC-1")
	identity := command.Status.Identity
	signals := map[domain.ProcessIdentity][]syscall.Signal{}
	control := proc.NewProcessControl(proc.ProcessControlData{
		Inspector: freezeObservations{identity.PID: command}, EffectiveUID: freezeTestUID,
		OpenHandle: func(pid int) (proc.IProcessHandle, error) {
			if pid != identity.PID {
				return nil, syscall.ESRCH
			}
			return &fakeProcessHandle{instance: identity, signals: signals}, nil
		},
	})

	sent, err := control.SignalInstance(t.Context(), identity, syscall.SIGSTOP)

	require.NoError(t, err)
	require.True(t, sent)
	require.Equal(t, map[domain.ProcessIdentity][]syscall.Signal{identity: {syscall.SIGSTOP}}, signals)
}

func TestSignalInstanceRefusesReusedAndUnverifiedIdentities(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"ReusedAtOpen", "ExitedAfterOpen", "OtherBoot", "OtherNamespace", "IncompleteIdentity", "OpenDenied",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			command := fakeFreezeProcess(51, 1, "go", "/runs/ABC-1")
			stable := fakeFreezeProcess(52, 1, "tee", "/runs/ABC-1")
			expected := command.Status.Identity
			pid := expected.PID
			replacement := command
			replacement.Status.Identity.StartTicks++
			observations := freezeObservations{pid: command, stable.Status.Identity.PID: stable}
			signals := map[domain.ProcessIdentity][]syscall.Signal{}
			switch name {
			case "OtherBoot":
				expected.BootID = "boot-b"
			case "OtherNamespace":
				expected.PIDNamespace++
			case "IncompleteIdentity":
				expected.StartTicks = 0
			}
			control := proc.NewProcessControl(proc.ProcessControlData{
				Inspector: observations, EffectiveUID: freezeTestUID,
				OpenHandle: func(openPID int) (proc.IProcessHandle, error) {
					if openPID == pid && name == "OpenDenied" {
						return nil, syscall.EACCES
					}
					if openPID == pid && name == "ReusedAtOpen" {
						observations[pid] = replacement
					}
					h := &fakeProcessHandle{instance: observations[openPID].Status.Identity, signals: signals}
					if openPID == pid && name == "ExitedAfterOpen" {
						h.exitOnSignal = func() { observations[pid] = replacement }
					}
					return h, nil
				},
			})

			sent, err := control.SignalInstance(t.Context(), expected, syscall.SIGCONT)
			controlSent, controlErr := control.SignalInstance(t.Context(), stable.Status.Identity, syscall.SIGCONT)

			require.False(t, sent)
			if name == "OpenDenied" {
				require.ErrorIs(t, err, syscall.EACCES)
			}
			require.NoError(t, controlErr)
			require.True(t, controlSent)
			require.Equal(t, map[domain.ProcessIdentity][]syscall.Signal{stable.Status.Identity: {syscall.SIGCONT}}, signals)
		})
	}
}

func TestFreezeCandidatesVerifyWrappedAgentsAndAncestry(t *testing.T) {
	t.Parallel()
	const own = "/runs/ABC-1"
	for _, tc := range []struct {
		name   string
		change func(map[int]proc.ProcessInfo)
		owned  bool
	}{
		{name: "NodeClaudeUnderTerminal", owned: true},
		{name: "ShellWrappedAntigravity", owned: true, change: func(all map[int]proc.ProcessInfo) {
			agent := fakeFreezeProcess(10, 5, "sh", own)
			agent.Args = []string{"/bin/sh", "/bin/antigravity"}
			all[10] = agent
		}},
		{name: "TerminalInAnotherRun", change: func(all map[int]proc.ProcessInfo) {
			host := all[5]
			host.WorkingDir = "/runs/ABC-10"
			all[5] = host
		}},
		{name: "DeletedAgentDirectory", change: func(all map[int]proc.ProcessInfo) {
			agent := all[10]
			agent.WorkingDir = "/runs/ABC-1 (deleted)"
			all[10] = agent
		}},
		{name: "ParentNamespaceMismatch", change: func(all map[int]proc.ProcessInfo) {
			agent := all[10]
			agent.Status.Identity.PIDNamespace++
			all[10] = agent
		}},
		{name: "ReusedParent", change: func(all map[int]proc.ProcessInfo) {
			agent := all[10]
			agent.Status.Identity.StartTicks = all[11].Status.Identity.StartTicks + 1
			all[10] = agent
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host := fakeFreezeProcess(5, 1, "opencode-pty", "/host")
			agent := fakeFreezeProcess(10, 5, "node", own)
			agent.Args = []string{"node", "/lib/@anthropic-ai/claude-code/cli.js"}
			command := fakeFreezeProcess(11, 10, "go", own)
			all := freezeObservations{5: host, 10: agent, 11: command}
			if tc.change != nil {
				tc.change(all)
			}
			control := proc.NewProcessControl(proc.ProcessControlData{Inspector: all, EffectiveUID: freezeTestUID})

			got, err := control.FreezeCandidates(t.Context(), own, []string{"/runs/ABC-10"})

			require.NoError(t, err)
			if tc.owned {
				require.Equal(t, []domain.ProcessStatus{command.Status}, got)
			} else {
				require.Empty(t, got)
			}
		})
	}
}

func TestSignalInstanceRechecksProcessRoleAndStopStateAfterOpeningHandle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		change  func(*proc.ProcessInfo)
		refused bool
	}{
		{name: "ExecBecameHarness", refused: true, change: func(p *proc.ProcessInfo) {
			p.Executable = "/usr/bin/opencode-pty"
		}},
		{name: "EffectiveUIDChanged", refused: true, change: func(p *proc.ProcessInfo) {
			p.EffectiveUID++
		}},
		{name: "TracerAttached", refused: true, change: func(p *proc.ProcessInfo) {
			p.Status.State = 't'
		}},
		{name: "AlreadyStopped", change: func(p *proc.ProcessInfo) {
			p.Status.State = 'T'
		}},
		{name: "StopAlreadyPending", change: func(p *proc.ProcessInfo) {
			p.Status.StopPending = true
		}},
		{name: "ProcessExited", change: func(p *proc.ProcessInfo) {
			p.Status.State = 'Z'
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			command := fakeFreezeProcess(61, 1, "go", "/runs/ABC-1")
			id := command.Status.Identity
			all := freezeObservations{id.PID: command}
			signals := map[domain.ProcessIdentity][]syscall.Signal{}
			control := proc.NewProcessControl(proc.ProcessControlData{
				Inspector: all, EffectiveUID: freezeTestUID,
				OpenHandle: func(pid int) (proc.IProcessHandle, error) {
					tc.change(&command)
					all[pid] = command
					return &fakeProcessHandle{instance: id, signals: signals}, nil
				},
			})

			sent, err := control.SignalInstance(t.Context(), id, syscall.SIGSTOP)

			require.False(t, sent)
			require.Empty(t, signals)
			if tc.refused {
				require.ErrorContains(t, err, "not safe to signal")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSignalInstanceNeverFallsBackWhenPlatformHasNoHandle(t *testing.T) {
	t.Parallel()
	command := fakeFreezeProcess(71, 1, "go", "/runs/ABC-1")
	control := proc.NewProcessControl(proc.ProcessControlData{
		Inspector: freezeObservations{71: command}, EffectiveUID: freezeTestUID,
	})

	sent, err := control.SignalInstance(t.Context(), command.Status.Identity, syscall.SIGCONT)

	require.ErrorContains(t, err, "identity-bound process signaling is unavailable")
	require.False(t, sent)
}

type trackedProcessHandle struct {
	fakeProcessHandle
	closes int
}

func (h *trackedProcessHandle) Close() error {
	h.closes++
	return nil
}

// a process that enters another run during handle acquisition must not receive STOP.
func TestStopOwnedInstanceRechecksScopeAfterOpeningHandle(t *testing.T) {
	t.Parallel()
	const own, sibling = "/runs/ABC-1", "/runs/ABC-2"
	for _, tc := range []struct {
		name string
		dir  string
		want []syscall.Signal
	}{
		{name: "owned child in shared cache", dir: "/cache/build", want: []syscall.Signal{syscall.SIGSTOP}},
		{name: "child crosses into sibling", dir: sibling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agent := fakeFreezeProcess(81, 1, "opencode", own)
			child := fakeFreezeProcess(82, 81, "go", own)
			id := child.Status.Identity
			all := freezeObservations{agent.Status.Identity.PID: agent, id.PID: child}
			signals := map[domain.ProcessIdentity][]syscall.Signal{}
			handle := &trackedProcessHandle{fakeProcessHandle: fakeProcessHandle{instance: id, signals: signals}}
			control := proc.NewProcessControl(proc.ProcessControlData{
				Inspector: all, EffectiveUID: freezeTestUID,
				OpenHandle: func(pid int) (proc.IProcessHandle, error) {
					require.Equal(t, id.PID, pid)
					child.WorkingDir = tc.dir
					all[pid] = child
					return handle, nil
				},
			})
			candidates, err := control.FreezeCandidates(t.Context(), own, []string{sibling})
			require.NoError(t, err)
			require.Equal(t, []domain.ProcessStatus{child.Status}, candidates)

			sent, err := control.StopOwnedInstance(t.Context(), candidates[0].Identity, own, []string{sibling})

			require.NoError(t, err)
			require.Equal(t, len(tc.want) != 0, sent)
			require.Equal(t, tc.want, signals[id])
			require.Equal(t, 1, handle.closes)
		})
	}
}
