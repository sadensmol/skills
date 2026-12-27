package proc_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sadensmol/autopilot/internal/proc"
)

// state is the ps state of a process: it starts with T while the process is stopped.
func state(t *testing.T, pid int) string {
	t.Helper()
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		t.Fatalf("cannot read the state of process %d: %v", pid, err)
	}
	return strings.TrimSpace(string(out))
}

func waitState(t *testing.T, pid int, stopped bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for strings.HasPrefix(state(t, pid), "T") != stopped {
		if time.Now().After(deadline) {
			t.Fatalf("process %d: state %q, want stopped=%v", pid, state(t, pid), stopped)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestUnderFindsAProcessInTheFolderAndItsChildren(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("sh", "-c", "cd / && sleep 60 & wait")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil {
			t.Logf("cannot kill the test shell: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Logf("test shell ended: %v", err)
		}
	})
	sys := proc.New()
	var pids []int
	deadline := time.Now().Add(5 * time.Second)
	for len(pids) < 2 && time.Now().Before(deadline) {
		var err error
		if pids, err = sys.Under(context.Background(), dir); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// the child left the folder, so only the walk from its parent finds it
	if !slices.Contains(pids, cmd.Process.Pid) || len(pids) < 2 {
		t.Fatalf("pids = %v, want the shell %d and its children", pids, cmd.Process.Pid)
	}
}

func TestStopAndContinue(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil {
			t.Logf("cannot kill the test sleep: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Logf("test sleep ended: %v", err)
		}
	})
	sys := proc.New()

	if err := sys.Stop([]int{cmd.Process.Pid}); err != nil {
		t.Fatal(err)
	}
	waitState(t, cmd.Process.Pid, true)
	if err := sys.Continue([]int{cmd.Process.Pid, 1 << 22}); err != nil {
		t.Fatalf("a gone process must be skipped: %v", err)
	}
	waitState(t, cmd.Process.Pid, false)
}

func TestSampleReadsTheLoad(t *testing.T) {
	r, err := proc.New().Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.CPUs <= 0 || r.Load1 < 0 || r.MemAvailable > r.MemTotal {
		t.Fatalf("sample = %+v", r)
	}
}

func TestToolsListsOnlyTheDetachedProcesses(t *testing.T) {
	dir := t.TempDir()
	session := exec.Command("sh", "-c", "sleep 60 & wait")
	session.Dir = dir
	if err := session.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Process.Kill(); err != nil {
			t.Logf("cannot kill the test shell: %v", err)
		}
		if err := session.Wait(); err != nil {
			t.Logf("test shell ended: %v", err)
		}
	})
	out, err := exec.Command("sh", "-c", fmt.Sprintf("cd %s || exit; sleep 61 >/dev/null 2>&1 & echo $!", dir)).Output()
	if err != nil {
		t.Fatal(err)
	}
	tool, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := proc.New().Kill([]int{tool}); err != nil {
			t.Logf("cannot kill the test tool: %v", err)
		}
	})
	sys := proc.New()
	var all []int
	deadline := time.Now().Add(5 * time.Second)
	for len(all) < 3 && time.Now().Before(deadline) {
		if all, err = sys.Under(context.Background(), dir); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	tools, err := sys.Tools(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(tools, []int{tool}) {
		t.Fatalf("tools = %v, want only the detached sleep %d (all: %v)", tools, tool, all)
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

func TestMemoryCountsTheProcessesAndSkipsAGoneOne(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("memory is read from /proc on Linux only")
	}
	sys := proc.New()

	own, err := sys.Memory(context.Background(), []int{os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	withGone, err := sys.Memory(context.Background(), []int{os.Getpid(), 1 << 30})
	if err != nil {
		t.Fatal(err)
	}

	if own == 0 {
		t.Fatal("the memory of this process is 0")
	}
	if withGone < own {
		t.Fatalf("a gone process lowered the sum: %d < %d", withGone, own)
	}
}

func TestMemoryCountsEachPIDOnce(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("memory is read from /proc on Linux only")
	}
	sys := proc.New()
	own, err := sys.Memory(context.Background(), []int{os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	duplicates, err := sys.Memory(context.Background(), []int{os.Getpid(), os.Getpid(), os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if duplicates > own*3/2+4<<20 {
		t.Fatalf("duplicate PIDs inflated PSS: own=%d duplicate=%d", own, duplicates)
	}
}

func TestDetachedTestProcessesStayScopedForBothHarnesses(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("setsid and PSS require Linux")
	}
	for _, harness := range []string{"claude", "opencode"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			outside := t.TempDir()
			program := fmt.Sprintf("%s/%s", outside, harness)
			if out, err := exec.Command("cp", "/bin/sleep", program).CombinedOutput(); err != nil {
				t.Fatalf("cannot copy the harness helper: %v: %s", err, out)
			}
			agent := exec.Command(program, "60")
			agent.Dir = outside
			if err := agent.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := agent.Process.Signal(syscall.SIGTERM); err != nil {
					t.Errorf("cannot stop the harness helper: %v", err)
				}
				if err := agent.Wait(); err != nil {
					t.Logf("harness helper exited: %v", err)
				}
			}()
			starter := exec.Command("sh", "-c", "setsid sleep 60 </dev/null >/dev/null 2>&1 & echo $!")
			starter.Dir = dir
			out, err := starter.Output()
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
					t.Errorf("cannot stop the detached helper: %v", err)
				}
			}()
			sys := proc.New()
			deadline := time.Now().Add(5 * time.Second)
			for {
				pids, err := sys.Under(context.Background(), dir)
				if err != nil {
					t.Fatal(err)
				}
				if slices.Contains(pids, agent.Process.Pid) {
					t.Fatal("unrelated harness entered the test scope")
				}
				if slices.Contains(pids, pid) {
					used, err := sys.Memory(context.Background(), pids)
					if err != nil || used == 0 {
						t.Fatalf("detached process PSS unavailable: %d, %v", used, err)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("detached server left the checkout scope")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestCPUTimeGrowsWithWork(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cpu time is read from /proc on Linux only")
	}
	sys := proc.New()
	pid := []int{os.Getpid()}
	before, err := sys.CPUTime(context.Background(), pid)
	if err != nil {
		t.Fatal(err)
	}

	for start := time.Now(); time.Since(start) < 300*time.Millisecond; {
	}
	after, err := sys.CPUTime(context.Background(), append(pid, 1<<30))

	if err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatalf("the cpu time did not grow with work: %s then %s", before, after)
	}
}

func TestCPUTimesIncludeReapedChildren(t *testing.T) {
	t.Parallel()
	parent := exec.Command("sh", "-c", "sh -c 'while :; do :; done' & echo $!; wait; echo reaped; read line")
	input, err := parent.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := input.Close(); err != nil {
			t.Logf("cannot close the parent input: %v", err)
		}
		if err := parent.Wait(); err != nil {
			t.Logf("parent shell ended: %v", err)
		}
	})
	lines := bufio.NewReader(output)
	line, err := lines.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	sys := proc.New()
	var used time.Duration
	for deadline := time.Now().Add(30 * time.Second); used < 300*time.Millisecond; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the child used only %s of cpu", used)
		}
		if used, err = sys.CPUTime(t.Context(), []int{child}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sys.Kill([]int{child}); err != nil {
		t.Fatal(err)
	}
	if line, err := lines.ReadString('\n'); err != nil || strings.TrimSpace(line) != "reaped" {
		t.Fatalf("the parent did not reap its child: %q, %v", line, err)
	}

	times, err := sys.CPUTimes(t.Context(), []int{parent.Process.Pid})

	if err != nil {
		t.Fatal(err)
	}
	if times[parent.Process.Pid] < used {
		t.Fatalf("cpu time of the parent = %s, want at least the %s its reaped child used", times[parent.Process.Pid], used)
	}
}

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

func startEchoingPID(t *testing.T, dir, program string, args ...string) int {
	t.Helper()
	cmd := exec.Command(program, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			t.Logf("cannot kill the test process group: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Logf("test process group ended: %v", err)
		}
	})
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func runWorktree(t *testing.T) (string, string) {
	t.Helper()
	runs := filepath.Join(t.TempDir(), ".autopilot-runs")
	worktree := filepath.Join(runs, "ACM-7", "acme-api")
	if err := os.MkdirAll(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	return runs, worktree
}

func harnessProgram(t *testing.T, name string) string {
	t.Helper()
	program := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("cp", "/bin/sh", program).CombinedOutput(); err != nil {
		t.Fatalf("cannot copy the harness helper: %v: %s", err, out)
	}
	return program
}

func TestWorksInSeesAProcessInTheFolderButNotInASiblingFolder(t *testing.T) {
	runs, worktree := runWorktree(t)
	sibling := fmt.Sprintf("%s-old", runs)
	if err := os.MkdirAll(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	inside := startEchoingPID(t, worktree, "sh", "-c", "echo $$; exec sleep 60")
	beside := startEchoingPID(t, sibling, harnessProgram(t, "claude"), "-c", "sh -c 'echo $$; exec sleep 60'; exit $?")
	sys := proc.New()

	for _, dir := range []string{runs, worktree} {
		works, err := sys.WorksIn(t.Context(), inside, dir)
		if err != nil {
			t.Fatal(err)
		}
		if !works {
			t.Errorf("process %d works in %s, but WorksIn(%s) = false", inside, worktree, dir)
		}
	}
	works, err := sys.WorksIn(t.Context(), beside, runs)
	if err != nil {
		t.Fatal(err)
	}
	if works {
		t.Errorf("the claude session child %d works in the sibling folder %s, but WorksIn(%s) = true", beside, sibling, runs)
	}
}

func TestWorksInSeesAChildThatLeftTheFolder(t *testing.T) {
	runs, worktree := runWorktree(t)
	child := startEchoingPID(t, worktree, "sh", "-c", "sh -c 'cd / && echo $$ && exec sleep 60'; exit $?")

	works, err := proc.New().WorksIn(t.Context(), child, runs)

	if err != nil {
		t.Fatal(err)
	}
	if !works {
		t.Errorf("process %d left %s with cd, but its parent still works there: WorksIn = false", child, worktree)
	}
}

func TestWorksInStopsAtTheHarnessSessionOfEachHarness(t *testing.T) {
	for _, harness := range []string{"claude", "opencode", "agy"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			runs, worktree := runWorktree(t)
			outside := t.TempDir()
			program := harnessProgram(t, harness)
			inSession := startEchoingPID(t, worktree, program, "-c", "sh -c 'cd / && echo $$ && exec sleep 60'; exit $?")
			underHost := startEchoingPID(t, worktree, "sh", "-c", `(cd "$1" && exec "$2" -c "$3"); exit $?`, "host", outside, program, "sh -c 'echo $$; exec sleep 60'; exit $?")
			sys := proc.New()

			works, err := sys.WorksIn(t.Context(), inSession, runs)
			if err != nil {
				t.Fatal(err)
			}
			if !works {
				t.Errorf("the %s session works in %s, but its child %d that left it is not seen", harness, worktree, inSession)
			}
			works, err = sys.WorksIn(t.Context(), underHost, runs)
			if err != nil {
				t.Fatal(err)
			}
			if works {
				t.Errorf("the %s session works outside the runs folder; its host above the session must not count for %d", harness, underHost)
			}
		})
	}
}

func TestWorksInSeesARunSessionThroughAProcessNamedLikeAHarness(t *testing.T) {
	// a run agent must not escape the check by starting a copy named like a harness outside its worktree
	for _, harness := range []string{"claude", "opencode", "agy"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			runs, worktree := runWorktree(t)
			outside := t.TempDir()
			session := harnessProgram(t, harness)
			impostor := harnessProgram(t, harness)
			caller := startEchoingPID(t, worktree, session, "-c", `(cd "$1" && exec "$2" -c "$3"); exit $?`, "session", outside, impostor, "sh -c 'echo $$; exec sleep 60'; exit $?")

			works, err := proc.New().WorksIn(t.Context(), caller, runs)

			if err != nil {
				t.Fatal(err)
			}
			if !works {
				t.Errorf("the %s session works in %s; a process named %s below it must not hide caller %d", harness, worktree, harness, caller)
			}
		})
	}
}

func TestWorksInFailsWhenItCannotReadTheCaller(t *testing.T) {
	// a caller whose process chain cannot be read must never count as one outside the runs folder
	cases := map[string]func(t *testing.T, worktree string) (context.Context, int){
		"the process list cannot be read": func(t *testing.T, _ string) (context.Context, int) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, os.Getpid()
		},
		"the caller is gone": func(t *testing.T, worktree string) (context.Context, int) {
			gone := exec.Command("sh", "-c", "exit 0")
			gone.Dir = worktree
			if err := gone.Run(); err != nil {
				t.Fatal(err)
			}
			return t.Context(), gone.Process.Pid
		},
		"the caller exited before its folder was read": func(t *testing.T, worktree string) (context.Context, int) {
			exited := exec.Command("sh", "-c", "exit 0")
			exited.Dir = worktree
			if err := exited.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = exited.Wait() })
			deadline := time.Now().Add(10 * time.Second)
			for !strings.HasPrefix(state(t, exited.Process.Pid), "Z") {
				if time.Now().After(deadline) {
					t.Fatalf("process %d did not exit", exited.Process.Pid)
				}
				time.Sleep(10 * time.Millisecond)
			}
			return t.Context(), exited.Process.Pid
		},
	}
	for name, caller := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runs, worktree := runWorktree(t)
			ctx, pid := caller(t, worktree)

			works, err := proc.New().WorksIn(ctx, pid, runs)

			if err == nil {
				t.Errorf("WorksIn(%d) = %v with no error; a caller it cannot read must be refused", pid, works)
			}
		})
	}
}
