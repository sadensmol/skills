package tests

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/proc"
)

const reparentedClient = `import os, socket, subprocess, sys, time
def ancestors(pid):
    chain = []
    while pid > 1 and len(chain) < 64:
        out = subprocess.run(["ps", "-o", "ppid=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
        if not out:
            break
        pid = int(out)
        chain.append(pid)
    return chain
while int(sys.argv[5]) in ancestors(os.getpid()):
    time.sleep(0.01)
os.chdir(sys.argv[2])
client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
client.connect(sys.argv[1])
client.sendall(sys.argv[3].encode())
answer = b""
while True:
    chunk = client.recv(65536)
    if not chunk:
        break
    answer += chunk
with open(sys.argv[4] + ".tmp", "wb") as out:
    out.write(answer)
os.rename(sys.argv[4] + ".tmp", sys.argv[4])
`

// callAsReparentedPeer sends the request from a double-forked setsid process started in worktree: it waits until the
// test is no longer its ancestor, moves to clientDir and only then connects.
func callAsReparentedPeer(t *testing.T, sock, worktree, clientDir string, req socket.Request) socket.Response {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("the peer client needs python3: %v", err)
	}
	dir := t.TempDir()
	script, answerFile := filepath.Join(dir, "reparented.py"), filepath.Join(dir, "answer.json")
	if err := os.WriteFile(script, []byte(reparentedClient), 0o600); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	launch := exec.Command("sh", "-c", `(setsid "$0" "$1" "$2" "$3" "$4" "$5" "$6" </dev/null >"$5.log" 2>&1 &); exit 0`, python, script, sock, clientDir, string(body), answerFile, strconv.Itoa(os.Getpid()))
	launch.Dir = worktree
	if out, err := launch.CombinedOutput(); err != nil {
		t.Fatalf("cannot start the reparented client: %v: %s", err, out)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if out, err := os.ReadFile(answerFile); err == nil {
			var answer socket.Response
			if err := json.Unmarshal(out, &answer); err != nil {
				t.Fatalf("cannot read the answer %q: %v", out, err)
			}
			return answer
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(answerFile + ".log")
			t.Fatalf("the reparented client got no answer: %s", log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (s *DocumentReviewTestSuite) guardedControl(verb string, handler socket.HandlerFunc) *CLISuite {
	control := new(CLISuite)
	control.SetT(s.T())
	control.SetupTest()
	mux := socket.NewMux()
	mux.Register(verb, socket.OutsideRunFolders(proc.New(), s.base, handler))
	control.start(mux)
	return control
}

func (s *DocumentReviewTestSuite) TestDetachedProcessThatLeftTheWorktreeCannotAdoptOrApprove() {
	// a run agent must not record an approval through a double-forked setsid child that left its worktree
	for _, verb := range []string{socket.VerbLocalReviewAdopt, socket.VerbLocalReviewApprove} {
		s.Run(verb, func() {
			child := s.childSuite()
			defer child.TearDownTest()
			checkout, head, _ := child.localDraft(verb == socket.VerbLocalReviewAdopt)
			var request socket.Request
			var control *CLISuite
			opened := ""
			if verb == socket.VerbLocalReviewAdopt {
				d := child.nativeApprovalFiles(checkout, head)
				control = child.guardedControl(verb, socket.NewNativeReviewAdoptHandler(child.reviews))
				request = socket.Request{Verb: verb, Key: string(statusRunKey), Repo: prRepo, File: d.Binding, Body: d.Result, Text: d.Reason, ExitCode: d.ExitCode}
			} else {
				opened = child.startLocalReview(head).ID
				ts := child.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
				control = child.guardedControl(verb, socket.NewThreadReviewApproveHandler(child.reviews))
				request = socket.Request{Verb: verb, Key: string(statusRunKey), Repo: prRepo, SHA: head, ThreadTS: ts}
			}
			defer control.TearDownTest()

			answer := callAsReparentedPeer(child.T(), control.sockPath, checkout, child.T().TempDir(), request)

			child.Equal(socket.CodeError, answer.Code, "a caller with no harness session in its lineage is refused: %s", answer.Output)
			if opened == "" {
				_, err := child.reviews.State(statusRunKey, prRepo)
				child.ErrorIs(err, domain.ErrNotFound, "a refused adoption stores no review")
			} else {
				child.Equal("open", child.localState().Decision)
				child.noApprovalEvent(opened)
			}
			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head))
		})
	}
}

func (s *DocumentReviewTestSuite) TestControlRoomHarnessSessionOutsideTheRunsFolderStillAdoptsAnApproval() {
	checkout, head, _ := s.localDraft(true)
	d := s.nativeApprovalFiles(checkout, head)
	binding, err := os.ReadFile(d.Binding)
	s.Require().NoError(err)
	control := s.guardedControl(socket.VerbLocalReviewAdopt, socket.NewNativeReviewAdoptHandler(s.reviews))
	defer control.TearDownTest()
	request := socket.Request{Verb: socket.VerbLocalReviewAdopt, Key: string(statusRunKey), Repo: prRepo, File: d.Binding, Body: d.Result, Text: d.Reason, ExitCode: d.ExitCode}
	controlRoom := s.T().TempDir()

	answer := callAsPeer(s.T(), peerCall{Socket: control.sockPath, Harness: "claude", Worktree: controlRoom, ClientDir: controlRoom, Request: request})

	s.Require().Equal(socket.CodeOK, answer.Code, answer.Error)
	record, err := s.reviews.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.requireApprovalEvent(record, domain.ApprovedByAdoption, fileDigest(binding))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}
