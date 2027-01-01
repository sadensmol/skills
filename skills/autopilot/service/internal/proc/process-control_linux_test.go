package proc

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	fixtureAgent = 10000001
	fixtureTool  = 10000002
	fixtureUID   = 1200
	fixtureTicks = 725
	fixtureBoot  = "test-boot"
)

type procfsFixture struct {
	root      string
	worktree  string
	namespace uint64
}

func newProcfsFixture(t *testing.T) procfsFixture {
	t.Helper()
	f := procfsFixture{root: t.TempDir(), worktree: t.TempDir()}
	self := strconv.Itoa(os.Getpid())
	require.NoError(t, os.Symlink(self, filepath.Join(f.root, "self")))
	f.write(t, filepath.Join(self, "status"), fmt.Sprintf("Name:\ttest\nNSpid:\t%s\n", self))
	f.write(t, filepath.Join(self, "ns/pid"), "")
	f.write(t, "sys/kernel/random/boot_id", fmt.Sprintf(" %s\n", fixtureBoot))
	var ns unix.Stat_t
	require.NoError(t, unix.Stat(filepath.Join(f.root, "self/ns/pid"), &ns))
	f.namespace = ns.Ino
	return f
}

func (f procfsFixture) write(t *testing.T, path, body string) {
	t.Helper()
	dst := filepath.Join(f.root, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o700))
	require.NoError(t, os.WriteFile(dst, []byte(body), 0o600))
}

func (f procfsFixture) process(t *testing.T, id domain.ProcessIdentity, parent int) {
	t.Helper()
	dir := strconv.Itoa(id.PID)
	f.write(t, filepath.Join(dir, "status"), fmt.Sprintf("Uid:\t99\t%d\t99\t99\nSigPnd:\t0\nShdPnd:\t0\n", fixtureUID))
	f.write(t, filepath.Join(dir, "stat"), procfsStat(id, parent, 'S'))
	f.write(t, filepath.Join(dir, "cmdline"), "go\x00test\x00")
	require.NoError(t, os.Mkdir(filepath.Join(f.root, dir, "ns"), 0o700))
	require.NoError(t, os.Link(filepath.Join(f.root, "self/ns/pid"), filepath.Join(f.root, dir, "ns/pid")))
	require.NoError(t, os.Symlink(f.worktree, filepath.Join(f.root, dir, "cwd")))
	require.NoError(t, os.Symlink("/bin/go", filepath.Join(f.root, dir, "exe")))
}

func procfsStat(id domain.ProcessIdentity, parent int, state byte) string {
	return fmt.Sprintf("%d (name with ) spaces) %c %d 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 %d\n", id.PID, state, parent, id.StartTicks)
}

func TestLinuxProcessDiscoveryParsesOwnershipAndPendingStop(t *testing.T) {
	t.Parallel()
	f := newProcfsFixture(t)
	agent := domain.ProcessIdentity{PID: fixtureAgent, StartTicks: fixtureTicks - 1, BootID: fixtureBoot, PIDNamespace: f.namespace}
	command := domain.ProcessIdentity{PID: fixtureTool, StartTicks: fixtureTicks, BootID: fixtureBoot, PIDNamespace: f.namespace}
	foreign := domain.ProcessIdentity{PID: fixtureTool + 1, StartTicks: fixtureTicks + 1, BootID: fixtureBoot, PIDNamespace: f.namespace}
	otherNS := domain.ProcessIdentity{PID: fixtureTool + 2, StartTicks: fixtureTicks + 2, BootID: fixtureBoot, PIDNamespace: f.namespace}
	f.process(t, agent, 1)
	f.process(t, command, agent.PID)
	f.process(t, foreign, agent.PID)
	f.process(t, otherNS, agent.PID)
	f.write(t, fmt.Sprintf("%d/cmdline", agent.PID), "node\x00/lib/@anthropic-ai/claude-code/cli.js\x00")
	f.write(t, fmt.Sprintf("%d/status", command.PID), fmt.Sprintf("Uid:\t99\t%d\t99\t99\nSigPnd:\t1\nShdPnd:\t%016x\n", fixtureUID, 1<<(unix.SIGSTOP-1)))
	f.write(t, fmt.Sprintf("%d/stat", command.PID), procfsStat(command, agent.PID, 'T'))
	f.write(t, fmt.Sprintf("%d/status", foreign.PID), fmt.Sprintf("Uid:\t%d\t99\t99\t99\n", fixtureUID))
	require.NoError(t, os.Remove(filepath.Join(f.root, fmt.Sprintf("%d/ns/pid", otherNS.PID))))
	f.write(t, fmt.Sprintf("%d/ns/pid", otherNS.PID), "")
	control := NewProcessControl(ProcessControlData{Inspector: procInspector{root: f.root, uid: fixtureUID}, EffectiveUID: fixtureUID})

	got, err := control.FreezeCandidates(t.Context(), f.worktree, nil)

	require.NoError(t, err)
	require.Equal(t, []domain.ProcessStatus{{Identity: command, State: 'T', StopPending: true}}, got)
}

func TestLinuxProcessInspectionRefusesUnverifiedProcfsScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		path string
		body string
		link string
		want string
	}{
		{name: "MissingSelf", path: "self", want: "identify the procfs PID view"},
		{name: "DifferentPIDView", path: "self", link: "1", want: "different PID views"},
		{name: "MissingStatus", path: "self/status", want: "verify the local PID view"},
		{name: "ParentMount", path: "self/status", body: fmt.Sprintf("NSpid:\t1\t%d\n", os.Getpid()), want: "local PID namespace"},
		{name: "MissingBoot", path: "sys/kernel/random/boot_id", want: "read boot identity"},
		{name: "MissingNamespace", path: "self/ns/pid", want: "read the local PID namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newProcfsFixture(t)
			path := filepath.Join(f.root, tc.path)
			require.NoError(t, os.Remove(path))
			if tc.body != "" {
				f.write(t, tc.path, tc.body)
			}
			if tc.link != "" {
				require.NoError(t, os.Symlink(tc.link, path))
			}
			control := NewProcessControl(ProcessControlData{Inspector: procInspector{root: f.root, uid: fixtureUID}})

			got, err := control.FreezeCandidates(t.Context(), f.worktree, nil)

			require.ErrorContains(t, err, tc.want)
			require.Empty(t, got)
		})
	}
}

func TestLinuxProcessInspectionRejectsIncompleteIdentity(t *testing.T) {
	t.Parallel()
	id := domain.ProcessIdentity{PID: fixtureTool, StartTicks: fixtureTicks, BootID: fixtureBoot}
	for _, tc := range []struct {
		name string
		file string
		body string
		gone bool
		want string
	}{
		{name: "InvalidUID", file: "status", body: "Uid:\t0\tbad\n", want: "parse process UID"},
		{name: "MissingEffectiveUID", file: "status", body: "Uid:\t0\n", want: "missing effective UID"},
		{name: "InvalidPendingSignalMask", file: "status", body: "ShdPnd:\tbroken\n", want: "parse pending process signals"},
		{name: "MissingCommandDelimiter", file: "stat", body: "10000002 go S 1", want: "invalid process statistics"},
		{name: "TruncatedStat", file: "stat", body: "10000002 (go) S 1", want: "incomplete process statistics"},
		{name: "InvalidParent", file: "stat", body: "10000002 (go) S bad 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 725", want: "parse parent PID"},
		{name: "InvalidStartTime", file: "stat", body: "10000002 (go) S 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 bad", want: "parse process start time"},
		{name: "Zombie", file: "stat", body: procfsStat(id, 1, 'Z')},
		{name: "EmptyCommandName", file: "cmdline", want: "no readable command name"},
		{name: "Exited", gone: true},
		{name: "MissingNamespace", file: "ns/pid", gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newProcfsFixture(t)
			expected := id
			expected.PIDNamespace = f.namespace
			if !tc.gone || tc.file != "" {
				f.process(t, expected, 1)
			}
			if tc.gone && tc.file != "" {
				require.NoError(t, os.Remove(filepath.Join(f.root, strconv.Itoa(id.PID), tc.file)))
			}
			if !tc.gone {
				f.write(t, filepath.Join(strconv.Itoa(id.PID), tc.file), tc.body)
			}
			control := NewProcessControl(ProcessControlData{Inspector: procInspector{root: f.root, uid: fixtureUID}})

			_, same, err := control.InspectInstance(t.Context(), expected)

			require.False(t, same)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestLinuxPIDFDRevalidatesSyntheticIdentityAndClosesAcquiredHandle(t *testing.T) {
	t.Parallel()
	const fd = 113
	for _, tc := range []struct {
		name     string
		replace  bool
		canceled bool
		openErr  error
		sendErr  error
		wantErr  error
		wantSend bool
	}{
		{name: "MatchingInstance", wantSend: true},
		{name: "ReusedAfterOpen", replace: true},
		{name: "CanceledAfterOpen", canceled: true, wantErr: context.Canceled},
		{name: "ExitedBeforeOpen", openErr: syscall.ESRCH},
		{name: "NoPIDFDSupport", openErr: syscall.ENOSYS, wantErr: syscall.ENOSYS},
		{name: "ExitedBeforeSend", sendErr: syscall.ESRCH, wantSend: true},
		{name: "SendDenied", sendErr: syscall.EPERM, wantErr: syscall.EPERM, wantSend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newProcfsFixture(t)
			id := domain.ProcessIdentity{PID: fixtureTool, StartTicks: fixtureTicks, BootID: fixtureBoot, PIDNamespace: f.namespace}
			f.process(t, id, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var attempted, closed []int
			ops := pidfdOps{
				open: func(pid, flags int) (int, error) {
					require.Equal(t, id.PID, pid)
					require.Zero(t, flags)
					if tc.replace {
						replacement := id
						replacement.StartTicks++
						f.write(t, fmt.Sprintf("%d/stat", id.PID), procfsStat(replacement, 1, 'S'))
					}
					if tc.canceled {
						cancel()
					}
					return fd, tc.openErr
				},
				sendSignal: func(handle int, sig syscall.Signal, info *unix.Siginfo, flags int) error {
					require.Equal(t, syscall.SIGCONT, sig)
					require.Nil(t, info)
					require.Zero(t, flags)
					attempted = append(attempted, handle)
					return tc.sendErr
				},
				close: func(handle int) error {
					closed = append(closed, handle)
					return nil
				},
			}
			control := NewProcessControl(ProcessControlData{
				Inspector: procInspector{root: f.root, uid: fixtureUID}, EffectiveUID: fixtureUID,
				OpenHandle: ops.openHandle,
			})

			sent, err := control.SignalInstance(ctx, id, syscall.SIGCONT)

			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantSend && tc.sendErr == nil, sent)
			if tc.wantSend {
				require.Equal(t, []int{fd}, attempted)
			} else {
				require.Empty(t, attempted)
			}
			if tc.openErr == nil {
				require.Equal(t, []int{fd}, closed)
			} else {
				require.Empty(t, closed)
			}
		})
	}
}
