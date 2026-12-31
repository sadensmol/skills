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
	"testing"
	"time"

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
