package tests

import (
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/proc"
)

// refusesRunWorktreeCallersButAdmitsTheControlRoom checks the real caller guard: every run worktree caller is
// refused, and a control-room harness session outside the runs folder still reaches the handler.
func (s *CLISuite) refusesRunWorktreeCallersButAdmitsTheControlRoom(req socket.Request) {
	rec := new(recorder)
	runs, worktree := s.runWorktree()
	mux := socket.NewMux()
	mux.Register(req.Verb, socket.OutsideRunFolders(proc.New(), runs, rec.Handle))
	s.start(mux)
	for _, caller := range []struct {
		name    string
		harness string
		dir     string
	}{
		{name: "a process in the worktree", dir: worktree},
		{name: "a claude session child that left the worktree", harness: "claude", dir: "/"},
		{name: "an opencode session child that left the worktree", harness: "opencode", dir: "/"},
		{name: "an agy session child that left the worktree", harness: "agy", dir: "/"},
	} {
		s.Run(caller.name, func() {
			answer := callAsPeer(s.T(), peerCall{Socket: s.sockPath, Harness: caller.harness, Worktree: worktree, ClientDir: caller.dir, Request: req})

			s.Equal(socket.CodeError, answer.Code, answer.Output)
		})
	}
	s.Empty(rec.reqs, "a refused request never reaches the approval handler")
	answer := callAsPeer(s.T(), peerCall{Socket: s.sockPath, Harness: "claude", Worktree: s.workspace, ClientDir: s.workspace, Request: req})
	s.Equal(socket.CodeOK, answer.Code, answer.Error)
	s.Len(rec.reqs, 1, "the control-room harness session still reaches the approval handler")
}
