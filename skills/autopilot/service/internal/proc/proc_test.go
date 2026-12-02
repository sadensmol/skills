package proc_test

import (
	"context"
	"os/exec"
	"slices"
	"strconv"
	"strings"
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
