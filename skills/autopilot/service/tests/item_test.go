package tests

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/controller/cli"
	"github.com/sadensmol/autopilot/internal/engine"
)

const (
	itemSocket  = "/tmp/ap-test.sock"
	itemRun     = "run-1"
	itemClaude  = "claude-session-1"
	treeTwoRows = `{"ok":true,"result":{"tree":{"workspaces":[{"name":"acme","sessions":[{"id":"run-1","realized":true},{"id":"sess-1","realized":true},{"id":"sess-2","realized":true},{"id":"sess-3","realized":true}]}]}}}`
	treeRunOnly = `{"ok":true,"result":{"tree":{"workspaces":[{"name":"acme","sessions":[{"id":"run-1","realized":true}]}]}}}`
)

type ItemTestSuite struct {
	suite.Suite
	base     string
	fake     string
	projects string
	env      map[string]string
}

func TestItemTestSuite(t *testing.T) {
	suite.Run(t, new(ItemTestSuite))
}

func (s *ItemTestSuite) SetupTest() {
	s.base = s.T().TempDir()
	s.fake = s.T().TempDir()
	config := s.T().TempDir()
	s.projects = filepath.Join(config, "projects")
	s.T().Setenv("FAKE_AGTERM_DIR", s.fake)
	s.writeTree(treeTwoRows)
	s.env = map[string]string{"AGTERM_SOCKET": itemSocket, "AGTERM_SESSION_ID": itemRun, "CLAUDE_CODE_SESSION_ID": itemClaude, "CLAUDE_CONFIG_DIR": config}
}

func (s *ItemTestSuite) writeTree(body string) {
	s.Require().NoError(os.WriteFile(filepath.Join(s.fake, "tree.json"), []byte(body), 0o644))
}

func (s *ItemTestSuite) item(args ...string) (int, string) {
	bin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
	s.Require().NoError(err)
	var out, errOut bytes.Buffer
	code := cli.RunEngine(append([]string{"item"}, args...), cli.Env{Getenv: func(k string) string { return s.env[k] }, AgtermBin: bin}, &out, &errOut)
	return code, errOut.String()
}

func (s *ItemTestSuite) mustItem(args ...string) {
	code, errOut := s.item(args...)
	s.Require().Equal(0, code, errOut)
	s.Require().Empty(errOut)
}

func (s *ItemTestSuite) calls(verb string) []string {
	data, err := os.ReadFile(filepath.Join(s.fake, "argv.log"))
	if os.IsNotExist(err) {
		return nil
	}
	s.Require().NoError(err)
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line = strings.ReplaceAll(line, "\t", " "); strings.HasPrefix(line, verb) {
			out = append(out, line)
		}
	}
	return out
}

func (s *ItemTestSuite) items() []engine.Item {
	items, err := engine.LoadItems(s.base)
	s.Require().NoError(err)
	return items
}

func (s *ItemTestSuite) TestOpen_GivesEachProblemARowUnderTheRunSessionWithoutAnAgent() {
	s.mustItem("open", s.base, "fb1-toggle=Toggle buttons in the rows", "fb1-shift=No layout shift")

	news := s.calls("session new")
	s.Require().Len(news, 2)
	s.Contains(news[0], "--parent run-1 --no-select")
	s.Contains(news[0], "--name Toggle buttons in the rows")
	s.Contains(news[0], " item view ")
	for _, n := range news {
		s.NotContains(n, "claude")
		s.NotContains(n, "opencode")
	}
	s.Contains(s.calls("session status")[0], "session status idle")
	s.Equal("sess-2", s.items()[1].RowID)
}

// viewingRows runs the viewer of a row while the row opens, as a fast viewer process does.
type viewingRows struct {
	base     string
	viewErrs []error
}

func (r *viewingRows) NewSession(_ context.Context, d agterm.NewSessionData) (string, error) {
	words := strings.Fields(d.Command)
	view := engine.ItemView{Base: r.base, ID: words[len(words)-1], Out: &bytes.Buffer{}}
	r.viewErrs = append(r.viewErrs, view.Step())
	return fmt.Sprintf("row-%d", len(r.viewErrs)), nil
}

func (r *viewingRows) State(context.Context, string) (agterm.SessionState, error) {
	return agterm.SessionState{}, nil
}

func (r *viewingRows) SetStatus(context.Context, string, string, bool) error { return nil }

func (r *viewingRows) Close(context.Context, string) error { return nil }

func (s *ItemTestSuite) TestOpen_AFastViewerFindsItsItem() {
	fake := &viewingRows{base: s.base}
	rows := engine.NewRows(engine.RowsData{Rows: fake, RunSession: itemRun, Program: "autopilot", Now: time.Now})

	warnings, err := rows.Open(s.T().Context(), s.base, []engine.OpenItem{{ID: "a", Label: "First"}, {ID: "b", Label: "Second"}})

	s.Require().NoError(err)
	s.Empty(warnings)
	s.Equal([]error{nil, nil}, fake.viewErrs)
	s.Equal("row-2", s.items()[1].RowID)
}

func (s *ItemTestSuite) TestOpen_AgainKeepsTheLiveRow() {
	s.mustItem("open", s.base, "a=First")
	s.mustItem("open", s.base, "a=First")

	s.Len(s.calls("session new"), 1)
	s.Len(s.items(), 1)
}

func (s *ItemTestSuite) TestStates_ShowOnTheRow() {
	s.mustItem("open", s.base, "a=First", "b=Second")
	s.mustItem("start", s.base, "a")
	s.mustItem("done", s.base, "a")
	s.mustItem("start", s.base, "b")
	s.mustItem("blocked", s.base, "b")

	status := s.calls("session status")[2:]
	s.Require().Len(status, 4)
	s.Contains(status[0], "status active --socket /tmp/ap-test.sock --target sess-1")
	s.Contains(status[1], "status completed --socket /tmp/ap-test.sock --target sess-1")
	s.Contains(status[3], "status blocked --socket /tmp/ap-test.sock --target sess-2")
}

func (s *ItemTestSuite) TestStart_BringsBackARowThatIsGone() {
	s.mustItem("open", s.base, "a=First")
	s.writeTree(treeRunOnly)

	s.mustItem("start", s.base, "a")

	s.Len(s.calls("session new"), 2)
	s.Equal("sess-2", s.items()[0].RowID)
}

func (s *ItemTestSuite) TestRowProblemsNeverStopTheWork() {
	s.Require().NoError(os.WriteFile(filepath.Join(s.fake, "new-fails"), nil, 0o644))
	code, errOut := s.item("open", s.base, "a=First")
	s.Equal(0, code)
	s.Contains(errOut, "WARN cannot open the row of a")
	code, _ = s.item("start", s.base, "a")
	s.Equal(0, code)
	s.Equal(engine.ItemActive, s.items()[0].State)

	s.env["AGTERM_SOCKET"] = ""
	code, errOut = s.item("done", s.base, "a")
	s.Equal(0, code)
	s.Contains(errOut, "no rows")
}

func (s *ItemTestSuite) TestClose_KeepsTheRowThatIsWorkedOn() {
	s.mustItem("open", s.base, "a=First", "b=Second")
	s.mustItem("start", s.base, "a")
	s.mustItem("done", s.base, "a")
	s.mustItem("start", s.base, "b")

	s.mustItem("close", s.base)

	closed := s.calls("session close")
	s.Require().Len(closed, 1)
	s.Contains(closed[0], "sess-1")
	s.Require().Len(s.items(), 1)
	s.Equal("b", s.items()[0].ID)
}

func (s *ItemTestSuite) TestWrongArguments() {
	for _, args := range [][]string{{}, {"open", s.base}, {"open", s.base, "a"}, {"start", s.base}, {"bogus", s.base}, {"close", s.base, "x"}} {
		code, errOut := s.item(args...)
		s.Equal(2, code, args)
		s.Contains(errOut, "usage")
	}
	code, errOut := s.item("open", s.base, "Bad_ID=x")
	s.Equal(1, code)
	s.Contains(errOut, "must match")
	code, errOut = s.item("start", s.base, "missing")
	s.Equal(1, code)
	s.Contains(errOut, "is not open")
}

// transcript appends a record to a subagent transcript of a Claude session.
func (s *ItemTestSuite) transcript(session, agent string, at time.Time, block string) {
	dir := filepath.Join(s.projects, "-work-acme", session, "subagents")
	s.Require().NoError(os.MkdirAll(dir, 0o755))
	f, err := os.OpenFile(filepath.Join(dir, agent+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	s.Require().NoError(err)
	_, err = fmt.Fprintf(f, `{"type":"assistant","timestamp":%q,"message":{"content":[%s]}}`+"\n", at.UTC().Format(time.RFC3339Nano), block)
	s.Require().NoError(err)
	s.Require().NoError(f.Close())
}

func (s *ItemTestSuite) view(id string) (*engine.ItemView, *bytes.Buffer) {
	var out bytes.Buffer
	return &engine.ItemView{Base: s.base, ID: id, Projects: s.projects, Out: &out}, &out
}

func (s *ItemTestSuite) TestView_ShowsOnlyTheWorkOnItsOwnProblem() {
	s.mustItem("open", s.base, "a=First", "b=Second")
	viewA, outA := s.view("a")
	viewB, outB := s.view("b")
	s.Require().NoError(viewA.Step())
	s.Contains(outA.String(), "First: waiting")

	s.transcript(itemClaude, "agent-1", time.Now(), `{"type":"text","text":"before any problem"}`)
	s.mustItem("start", s.base, "a")
	s.transcript(itemClaude, "agent-1", time.Now(), `{"type":"text","text":"fixing the toggle"}`)
	s.transcript(itemClaude, "agent-1", time.Now(), `{"type":"tool_use","name":"Edit","input":{"file_path":"web/list.js"}}`)
	s.transcript("other-session", "agent-9", time.Now(), `{"type":"text","text":"another run"}`)
	s.Require().NoError(viewA.Step())
	s.mustItem("done", s.base, "a")
	s.mustItem("start", s.base, "b")
	s.transcript(itemClaude, "agent-1", time.Now(), `{"type":"text","text":"fixing the shift"}`)
	s.Require().NoError(viewA.Step())
	s.Require().NoError(viewB.Step())

	s.Contains(outA.String(), "fixing the toggle\n• Edit web/list.js\n")
	s.Contains(outA.String(), "First: done")
	for _, not := range []string{"before any problem", "fixing the shift", "another run"} {
		s.NotContains(outA.String(), not)
	}
	s.Contains(outB.String(), "fixing the shift")
	s.NotContains(outB.String(), "fixing the toggle")
	s.Equal(1, strings.Count(outA.String(), "fixing the toggle"), "a line shows once")
}

func (s *ItemTestSuite) TestView_AProblemThatComesBackContinuesInItsRow() {
	s.mustItem("open", s.base, "a=First")
	for _, text := range []string{"round one", "round two"} {
		s.mustItem("open", s.base, "a=First")
		s.mustItem("start", s.base, "a")
		s.transcript(itemClaude, "agent-1", time.Now(), `{"type":"text","text":"`+text+`"}`)
		s.mustItem("done", s.base, "a")
		time.Sleep(2 * time.Millisecond)
		s.transcript(itemClaude, "agent-1", time.Now(), `{"type":"text","text":"between"}`)
		time.Sleep(2 * time.Millisecond)
	}
	view, out := s.view("a")

	s.Require().NoError(view.Step())

	s.Contains(out.String(), "round one\nround two\n")
	s.NotContains(out.String(), "between")
	s.Len(s.calls("session new"), 1)
}

func (s *ItemTestSuite) TestView_NeverSendsControlBytesToTheTerminal() {
	s.mustItem("open", s.base, "a=First")
	s.mustItem("start", s.base, "a")
	s.transcript(itemClaude, "agent-1", time.Now(), `{"type":"text","text":"x\u001b]0;owned\u0007y"}`)
	view, out := s.view("a")

	s.Require().NoError(view.Step())

	s.NotContains(out.String(), "\x1b")
	s.NotContains(out.String(), "\x07")
}

func (s *ItemTestSuite) TestView_WithoutClaudeTranscriptsShowsTheState() {
	s.env["CLAUDE_CODE_SESSION_ID"] = ""
	s.mustItem("open", s.base, "a=First")
	s.mustItem("start", s.base, "a")
	view, out := s.view("a")

	s.Require().NoError(view.Step())

	s.Contains(out.String(), "First: working")
}
