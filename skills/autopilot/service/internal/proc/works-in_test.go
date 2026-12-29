package proc_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sadensmol/autopilot/internal/proc"
)

func ancestorsOf(t *testing.T, pid int) []int {
	t.Helper()
	var chain []int
	for p := pid; p > 1 && len(chain) < 64; {
		out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(p)).Output()
		if err != nil {
			return chain
		}
		parent, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			t.Fatalf("cannot read the parent of %d: %q", p, out)
		}
		chain = append(chain, parent)
		p = parent
	}
	return chain
}

// startReparented starts, from dir, a double-forked setsid process that moved to leftTo and lost its parents.
func startReparented(t *testing.T, dir, leftTo string) int {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "orphan.pid")
	launch := exec.Command("sh", "-c", `(cd "$1" && exec $(command -v setsid) sh -c 'echo $$ > "$0.tmp" && mv "$0.tmp" "$0"; exec sleep 60' "$2") </dev/null >/dev/null 2>&1 & exit 0`, "launch", leftTo, pidFile)
	launch.Dir = dir
	if out, err := launch.CombinedOutput(); err != nil {
		t.Fatalf("cannot start the reparented process: %v: %s", err, out)
	}
	pid := 0
	deadline := time.Now().Add(10 * time.Second)
	for {
		if body, err := os.ReadFile(pidFile); err == nil {
			if pid, err = strconv.Atoi(strings.TrimSpace(string(body))); err != nil {
				t.Fatalf("cannot read the reparented pid %q", body)
			}
			if !slices.Contains(ancestorsOf(t, pid), os.Getpid()) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d was not reparented away from the test", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func TestWorksInRefusesACallerThatLeftTheRunThroughADetachedProcess(t *testing.T) {
	// a run agent must not escape the check with a double-forked setsid child that left its worktree
	runs, worktree := runWorktree(t)
	caller := startReparented(t, worktree, t.TempDir())

	works, err := proc.New().WorksIn(t.Context(), caller, runs)

	if err == nil && !works {
		t.Errorf("WorksIn(%d) = false with no error; caller lineage %v passes no harness session, so the caller must be refused", caller, ancestorsOf(t, caller))
	}
}

func TestWorksInAllowsAHarnessSessionOutsideTheRunsFolder(t *testing.T) {
	for _, harness := range []string{"claude", "opencode", "agy"} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			runs, _ := runWorktree(t)
			caller := startEchoingPID(t, t.TempDir(), harnessProgram(t, harness), "-c", "sh -c 'echo $$; exec sleep 60'; exit $?")

			works, err := proc.New().WorksIn(t.Context(), caller, runs)

			if err != nil || works {
				t.Errorf("WorksIn(%d) = %v, %v; a %s session outside the runs folder is the control room and must be allowed", caller, works, err, harness)
			}
		})
	}
}
