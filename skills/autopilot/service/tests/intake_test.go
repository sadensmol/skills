package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/cli"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gate/profile"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	ownerID   = "UOWNER"
	botUserID = "UBOT"
	channelID = "CWIDGETS"
)

type startedRun struct {
	Run     domain.Run
	Product config.Project
}

// runStarter stands in for the run start of S7.
type runStarter struct {
	mu      sync.Mutex
	started []startedRun
	revived []startedRun
	wakes []string
	err     error
	// live makes Revive find a live session and do nothing.
	live bool
}

func (r *runStarter) Deliver(_ context.Context, key domain.IssueKey, line string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wakes = append(r.wakes, fmt.Sprintf("%s: %s", key, line))
	return nil
}

func (r *runStarter) Revive(_ context.Context, run domain.Run, product config.Project) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live {
		return false, nil
	}
	r.revived = append(r.revived, startedRun{Run: run, Product: product})
	return true, nil
}

func (r *runStarter) Revived() []startedRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]startedRun(nil), r.revived...)
}

func (r *runStarter) Start(_ context.Context, run domain.Run, product config.Project) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, startedRun{Run: run, Product: product})
	return r.err
}

func (r *runStarter) Started() []startedRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]startedRun(nil), r.started...)
}

// mainTests stands in for the default branch tests of the test commands.
type mainTests struct {
	mu      sync.Mutex
	started []usecase.MainTest
	stopped []string
	// busy refuses every start until StopCurrent frees the device.
	busy bool
	stopErr error
	ended bool
}

func (m *mainTests) TestMain(_ context.Context, t usecase.MainTest) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy {
		return false, nil
	}
	m.started = append(m.started, t)
	m.ended = false
	return true, nil
}

func (m *mainTests) StopMain(_ context.Context, _, threadTS, repo string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopErr != nil {
		return false, m.stopErr
	}
	m.stopped = append(m.stopped, threadTS+" "+repo)
	m.ended = true
	return true, nil
}

func (m *mainTests) StopCurrent(_ context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = append(m.stopped, "current")
	m.busy = false
	m.ended = true
	return true, nil
}

func (m *mainTests) Started() []usecase.MainTest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]usecase.MainTest(nil), m.started...)
}

func (m *mainTests) Current() (domain.TestSlot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.started) == 0 || m.ended { return domain.TestSlot{}, false, nil }
	last := m.started[len(m.started)-1]
	return domain.TestSlot{ThreadTS: last.ThreadTS, Repo: last.Repo.Name, CardChannel: last.ChannelID}, true, nil
}

func (m *mainTests) Stopped() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.stopped...)
}

// shownBoards stands in for the status board: it keeps the status commands and their projects.
type shownBoards struct {
	mu       sync.Mutex
	shown    []controllerslack.Message
	projects []config.Project
}

func (b *shownBoards) Show(_ context.Context, m controllerslack.Message, product config.Project) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.shown = append(b.shown, m)
	b.projects = append(b.projects, product)
	return nil
}

func (b *shownBoards) Shown() ([]controllerslack.Message, []config.Project) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]controllerslack.Message(nil), b.shown...), append([]config.Project(nil), b.projects...)
}

// controlRoom stands in for the agterm control room session: it keeps the lines typed into it.
type controlRoom struct {
	mu    sync.Mutex
	typed []string
	err   error
}

func (c *controlRoom) SessionByName(_ context.Context, _, name string) (string, error) {
	if c.err != nil {
		return "", c.err
	}
	return name, nil
}

func (c *controlRoom) Type(_ context.Context, _, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.typed = append(c.typed, text)
	return nil
}

func (c *controlRoom) Typed() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.typed...)
}

type IntakeTestSuite struct {
	Suite
	control       *controlRoom
	queue         *usecase.ControlQueue
	recoverySlack *recoverySlack
	filesDir      string
	linear        *FakeLinear
	slack         *FakeSlack
	starter       *runStarter
	replies       *countedReplies
	tests         *mainTests
	boards        *shownBoards
	runs          *repository.Run
	product       config.Project
	repoRoot      string
	handler       *controllerslack.Handler
	intake        *usecase.Intake
	created       []map[string]any
	failRunCreate bool
	decideErr     error
}

// failingRuns makes the run store fail on Create, as a full disk would.
type failingRuns struct {
	*repository.Run
	fail *bool
}

func (f failingRuns) Create(ctx context.Context, run domain.Run, now time.Time) (domain.Run, error) {
	if *f.fail {
		return domain.Run{}, errors.New("disk full")
	}
	return f.Run.Create(ctx, run, now)
}

func (s *IntakeTestSuite) runStore() usecase.IRunStore {
	return failingRuns{Run: s.runs, fail: &s.failRunCreate}
}

func TestIntakeTestSuite(t *testing.T) {
	suite.Run(t, new(IntakeTestSuite))
}

func (s *IntakeTestSuite) SetupTest() {
	s.Suite.SetupTest()
	s.linear = NewFakeLinear(s.T())
	s.slack = NewFakeSlack(s.T())
	s.starter = &runStarter{}
	s.replies = &countedReplies{}
	s.tests = &mainTests{}
	s.boards = &shownBoards{}
	s.control = &controlRoom{}
	s.queue = nil
	s.recoverySlack = nil
	s.filesDir = s.T().TempDir()
	s.runs = repository.NewRun(s.DB)
	s.created = nil
	s.decideErr = nil
	s.repoRoot = s.T().TempDir()
	s.product = config.Project{
		SlackChannel:  "widgets",
		LinearTeam:    "ACM",
		LinearProject: "widgets",
		Repos:         []config.Repo{{Name: "api", DefaultBranch: "main"}, {Name: "web", DefaultBranch: "main"}},
	}
	s.useTools("go", "uvx", "npx", "npm", "node")
	s.addRepo("api", "go.mod")
	s.addRepo("web", "go.mod")
	s.onLinear(nil)
	s.handler = s.newHandler()
}

// useTools puts only these fake tools on PATH, so the profile check does not depend on the machine.
func (s *IntakeTestSuite) useTools(names ...string) {
	dir := s.T().TempDir()
	for _, n := range names {
		s.Require().NoError(os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	}
	s.T().Setenv("PATH", dir)
}

// addRepo makes a repo folder that counts as a git checkout: it has a .git folder.
func (s *IntakeTestSuite) addRepo(name string, files ...string) {
	dir := filepath.Join(s.repoRoot, name)
	s.Require().NoError(os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	for _, f := range files {
		s.Require().NoError(os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644))
	}
}

func (s *IntakeTestSuite) registry() config.Registry {
	var b config.Registry
	b.Linear.Team = "ACM"
	b.Linear.DefaultLabel = "autopilot"
	b.Linear.Statuses = map[string]string{"todo": "Todo", "canceled": "Canceled"}
	b.Projects = []config.Project{s.product}
	return b
}

// onLinear installs the happy replies; extra replaces or adds handlers by operation.
func (s *IntakeTestSuite) onLinear(extra map[string]func(map[string]any) LinearReply) {
	s.linear.On("Viewer", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"viewer": map[string]any{"id": "u-key-owner", "name": "Key Owner", "organization": map[string]any{"urlKey": "acme"}}}}
	})
	s.linear.On("TeamByKey", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"teams": map[string]any{"nodes": []map[string]any{{"id": "team-1", "key": "ACM", "name": "Acme"}}}}}
	})
	s.linear.On("WorkflowStates", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"workflowStates": map[string]any{
			"nodes": []map[string]any{{"id": "st-backlog", "name": "Backlog", "type": "backlog"}, {"id": "st-todo", "name": "Todo", "type": "unstarted"},
				{"id": "st-canceled", "name": "Canceled", "type": "canceled"}},
			"pageInfo": map[string]any{"hasNextPage": false},
		}}}
	})
	s.linear.On("LabelByName", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issueLabels": map[string]any{"nodes": []map[string]any{{"id": "lb-1", "name": "autopilot", "team": map[string]any{"id": "team-1"}}}}}}
	})
	s.linear.On("ProjectByName", func(vars map[string]any) LinearReply {
		nodes := []map[string]any{}
		if vars["name"] == "widgets" {
			nodes = append(nodes, map[string]any{"id": "pr-widgets", "name": "widgets", "teams": map[string]any{"nodes": []map[string]any{{"id": "team-1"}}}})
		}
		return LinearReply{Data: map[string]any{"projects": map[string]any{"nodes": nodes}}}
	})
	s.linear.On("CreateIssue", func(vars map[string]any) LinearReply {
		s.created = append(s.created, vars["input"].(map[string]any))
		return LinearReply{Data: map[string]any{"issueCreate": map[string]any{"success": true, "issue": map[string]any{
			"id": "iss-1", "identifier": "ACM-7", "title": "t", "url": "https://linear.example/acme/issue/ACM-7", "branchName": "me/acm-7-t", "state": map[string]any{"name": "Todo"},
		}}}}
	})
	s.linear.On("Comment", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"commentCreate": map[string]any{"success": true}}}
	})
	s.linear.On("SetState", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issueUpdate": map[string]any{"success": true}}}
	})
	for op, fn := range extra {
		s.linear.On(op, fn)
	}
}

// countedReplies stands in for the asks: it counts the replies handed to them.
type countedReplies struct {
	mu    sync.Mutex
	count int
}

func (r *countedReplies) ThreadReply(context.Context, controllerslack.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count++
	return nil
}

func (r *countedReplies) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

func (s *IntakeTestSuite) newHandler() *controllerslack.Handler {
	client := linear.NewClient(s.linear.URL(), "fake-key", nil)
	var poster usecase.ISlack = slackpost.NewPoster(s.slack.API())
	if s.recoverySlack != nil {
		s.recoverySlack.ISlack = poster
		poster = s.recoverySlack
	}
	var control usecase.IControlRoom
	if s.queue != nil {
		control = s.queue
	}
	s.intake = usecase.NewIntake(usecase.IntakeData{
		Control:        control,
		BotUserID:       botUserID,
		Registry:        s.registry(),
		ChannelProducts: map[string]config.Project{channelID: s.product},
		RepoPath:        func(repo string) string { return filepath.Join(s.repoRoot, repo) },
		Linear:          client,
		Slack:           poster,
		Runs:            s.runStore(),
		Requests:        repository.NewIntakeRequest(s.DB),
		Waits:           repository.NewWait(s.DB),
		Starter:         s.starter,
		Replies:         s.replies,
		Tests:           s.tests,
		TestSlots:       s.tests,
		Board:           s.boards,
		Usable:          profile.Usable,
		AgtermWorkspace: "acme",
		Sessions:        s.control,
		FilesDir:        s.filesDir,
		Now:             s.Clock.Now,
	})
	return controllerslack.NewHandler(s.Ctx, controllerslack.HandlerData{OwnerID: ownerID, ChannelIDs: []string{channelID}, Intake: s.intake})
}

func (s *IntakeTestSuite) send(e slackevents.MessageEvent) {
	s.handler.Message(s.Ctx, &e)
	s.handler.Wait()
}

// request sends a top-level message and lets the control room decide that it asks for work, with its first line as
// the issue title. decideErr keeps the error of the decision.
func (s *IntakeTestSuite) request(e slackevents.MessageEvent) {
	s.send(e)
	ids := s.handedRequests()
	s.Require().NotEmpty(ids, "the message did not reach the control room")
	s.decideErr = s.decideIssue(ids[len(ids)-1], usecase.IssueDecision{Title: strings.Split(e.Text, "\n")[0]})
}

func (s *IntakeTestSuite) decideIssue(id int64, d usecase.IssueDecision) error {
	_, err := s.intake.DecideIssue(s.Ctx, id, d)
	return err
}

func ownerMessage(ts, text string) slackevents.MessageEvent {
	return slackevents.MessageEvent{User: ownerID, Channel: channelID, Text: text, TimeStamp: ts}
}

// fileMessage is an owner message with files attached, as Slack sends it.
func fileMessage(ts, text string, files ...slack.File) slackevents.MessageEvent {
	e := ownerMessage(ts, text)
	e.SubType = "file_share"
	e.Message = &slack.Msg{Files: files}
	return e
}

func (s *IntakeTestSuite) onFileUpload(asset string) *[]map[string]any {
	var uploads []map[string]any
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"FileUpload": func(vars map[string]any) LinearReply {
			uploads = append(uploads, vars)
			return LinearReply{Data: map[string]any{"fileUpload": map[string]any{"success": true, "uploadFile": map[string]any{
				"uploadUrl": s.linear.AssetURL(asset), "assetUrl": s.linear.AssetURL(asset),
				"headers": []map[string]any{{"key": "x-goog-meta", "value": "v"}},
			}}}}
		},
	})
	return &uploads
}

func (s *IntakeTestSuite) countOps(op string) int {
	n := 0
	for _, r := range s.linear.Requests() {
		if r.Operation == op {
			n++
		}
	}
	return n
}

func (s *IntakeTestSuite) TestIntake_OwnerRequest_CreatesIssueCardAndRun() {
	s.request(ownerMessage("1700000100.000100", "Add a health endpoint to the API\nso the load balancer can probe it"))

	s.Require().Len(s.created, 1)
	in := s.created[0]
	s.Equal("team-1", in["teamId"])
	s.Equal("Add a health endpoint to the API", in["title"])
	s.Equal("st-todo", in["stateId"])
	s.Equal("u-key-owner", in["assigneeId"])
	s.Equal([]any{"lb-1"}, in["labelIds"])
	s.Equal("pr-widgets", in["projectId"])
	desc := in["description"].(string)
	s.Contains(desc, "so the load balancer can probe it")
	s.Contains(desc, "https://slack.example/archives/CWIDGETS/p1700000100000100")

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal(channelID, posts[0].Channel)
	s.Equal("1700000100.000100", posts[0].ThreadTS)
	s.Contains(posts[0].Blocks, `"action_id":"cancel-run"`)
	s.Contains(posts[0].Blocks, `"value":"ACM-7"`)

	run, err := s.runs.FindByKey(s.Ctx, "ACM-7")
	s.Require().NoError(err)
	s.Equal("widgets", run.Product)
	s.Equal(channelID, run.ChannelID)
	s.Equal("1700000100.000100", run.RequestTS)
	s.Equal("1700000100.000100", run.ThreadTS)
	s.Equal(posts[0].TS, run.CardTS)
	s.Equal(domain.Phase("todo"), run.Phase)

	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey("ACM-7"), started[0].Run.IssueKey)
	s.Equal("widgets", started[0].Product.SlackChannel)
	s.Equal(0, s.countOps("Comment"))
}

func (s *IntakeTestSuite) TestIntake_AttachedImage_IsUploadedAndShownInTheIssue() {
	png := []byte("\x89PNG\r\n\x1a\nscreenshot")
	link := s.slack.AddFile("shot.png", png)
	uploads := s.onFileUpload("up-1")

	s.request(fileMessage("1700000150.000150", "fix the order of the list", slack.File{Name: "shot.png", Mimetype: "image/png", URLPrivateDownload: link}))

	s.Require().Len(s.created, 1)
	s.Contains(s.created[0]["description"], "![shot.png]("+s.linear.AssetURL("up-1")+")")
	s.Equal(png, s.linear.Asset("up-1"))
	s.Require().Len(*uploads, 1)
	s.Equal("shot.png", (*uploads)[0]["filename"])
	s.Equal("image/png", (*uploads)[0]["contentType"])
	s.EqualValues(len(png), (*uploads)[0]["size"])
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_AttachedFile_IsALinkInTheIssue() {
	link := s.slack.AddFile("log.txt", []byte("panic: boom"))
	s.onFileUpload("up-2")

	s.request(fileMessage("1700000160.000160", "fix the crash", slack.File{Name: "log.txt", Mimetype: "text/plain", URLPrivateDownload: link}))

	s.Require().Len(s.created, 1)
	s.Contains(s.created[0]["description"], "- [log.txt]("+s.linear.AssetURL("up-2")+")")
	s.Equal([]byte("panic: boom"), s.linear.Asset("up-2"))
}

func (s *IntakeTestSuite) TestIntake_AttachmentSlackWillNotServe_IssueStillStartsAndNamesIt() {
	// without the files:read scope slack answers a file link with its login page
	link := s.slack.AddFile("shot.png", []byte("<!DOCTYPE html><html><body>sign in</body></html>"))
	uploads := s.onFileUpload("up-3")

	s.request(fileMessage("1700000170.000170", "fix the order of the list", slack.File{Name: "shot.png", Mimetype: "image/png", URLPrivateDownload: link}))

	s.Require().Len(s.created, 1)
	s.Contains(s.created[0]["description"], "- shot.png: not copied from Slack")
	s.Empty(*uploads)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_NoLinearProject_IssueHasNoProject() {
	s.product.LinearProject = ""
	s.handler = s.newHandler()

	s.request(ownerMessage("1700000155.000155", "Add a health endpoint"))

	s.Require().Len(s.created, 1)
	s.NotContains(s.created[0], "projectId")
	s.Equal(0, s.countOps("ProjectByName"))
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_LinearProjectMissing_NoIssueAndOneReply() {
	s.product.LinearProject = "gizmos"
	s.handler = s.newHandler()
	m := ownerMessage("1700000160.000160", "Add a health endpoint")

	s.request(m)
	s.send(m)

	s.Empty(s.created)
	s.Empty(s.starter.Started())
	s.Equal(0, s.CountRows("run"))
	posts := s.plainPosts()
	s.Require().Len(posts, 1, "a redelivery stays quiet")
	s.Equal("1700000160.000160", posts[0].ThreadTS)
	s.Contains(posts[0].Text, "no issue was created")
	s.Contains(posts[0].Text, "no Linear project `gizmos` in team ACM")
	s.Equal(domain.IntakeRefused, s.requestRow("1700000160.000160").State)
}

func (s *IntakeTestSuite) TestIntake_MissingPart_IsAHandledRefusalNotAnError() {
	s.product.LinearProject = "gizmos"
	s.handler = s.newHandler()

	err := s.intake.NewRequest(s.Ctx, controllerslack.Message{ChannelID: channelID, UserID: ownerID, Text: "Add a health endpoint", TS: "1700000165.000165"})

	s.Require().NoError(err)
	ids := s.handedRequests()
	s.Require().Len(ids, 1)
	s.Require().NoError(s.decideIssue(ids[0], usecase.IssueDecision{Title: "Add a health endpoint"}))
	s.Len(s.plainPosts(), 1)
	s.Equal(domain.IntakeRefused, s.requestRow("1700000165.000165").State)
}

func (s *IntakeTestSuite) TestIntake_RepoMissing_NoIssueAndReplyNamesEveryMissingPart() {
	s.product.LinearProject = "gizmos"
	s.Require().NoError(os.RemoveAll(filepath.Join(s.repoRoot, "web")))
	s.Require().NoError(os.RemoveAll(filepath.Join(s.repoRoot, "api", ".git")))
	s.handler = s.newHandler()

	s.request(ownerMessage("1700000170.000170", "Add a health endpoint"))

	s.Empty(s.created)
	s.Empty(s.starter.Started())
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Contains(posts[0].Text, "no Linear project `gizmos`")
	s.Contains(posts[0].Text, "repo folder for `api` is not a git checkout")
	s.Contains(posts[0].Text, "no repo folder for `web`")
	s.NotContains(posts[0].Text, s.repoRoot)
	s.Equal(domain.IntakeRefused, s.requestRow("1700000170.000170").State)
}

func (s *IntakeTestSuite) TestIntake_ProjectLookupFails_RetryWorksAfterRecovery() {
	fail := true
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"ProjectByName": func(map[string]any) LinearReply {
			if fail {
				return LinearReply{Status: 503, Body: "down"}
			}
			return LinearReply{Data: map[string]any{"projects": map[string]any{"nodes": []map[string]any{
				{"id": "pr-widgets", "name": "widgets", "teams": map[string]any{"nodes": []map[string]any{{"id": "team-1"}}}},
			}}}}
		},
	})
	m := ownerMessage("1700000180.000180", "Add a health endpoint")

	s.request(m)

	s.Empty(s.created)
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Contains(posts[0].Text, "could not create the issue")
	s.NotContains(posts[0].Text, "down")
	s.False(s.requestRow("1700000180.000180").State.Terminal())

	fail = false
	s.request(m)

	s.Require().Len(s.created, 1)
	s.Equal("pr-widgets", s.created[0]["projectId"])
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_Ignored() {
	botMention := "<@" + botUserID + "> add a health endpoint"
	tests := map[string]slackevents.MessageEvent{
		"bot message":       {BotID: "B1", Channel: channelID, Text: "x", TimeStamp: "1.1"},
		"thread reply":      {User: ownerID, Channel: channelID, Text: "x", TimeStamp: "1.4", ThreadTimeStamp: "1.3"},
		"edit":              {User: ownerID, Channel: channelID, Text: "x", TimeStamp: "1.5", SubType: "message_changed"},
		"other channel":     {User: ownerID, Channel: "COTHER", Text: "x", TimeStamp: "1.6"},
		"mentions a user":   {User: ownerID, Channel: channelID, Text: "ask <@USOMEONE> to add it", TimeStamp: "1.7"},
		"mentions linear":   {User: ownerID, Channel: channelID, Text: "<@ULINEAR|linear> create an issue", TimeStamp: "1.8"},
		"mentions a team":   {User: ownerID, Channel: channelID, Text: "<!subteam^SGROUP> please look", TimeStamp: "1.9"},
		"mentions here":     {User: ownerID, Channel: channelID, Text: "<!here> look at this", TimeStamp: "1.11"},
		"mentions channel":  {User: ownerID, Channel: channelID, Text: "<!channel|channel> look", TimeStamp: "1.12"},
		"mentions everyone": {User: ownerID, Channel: channelID, Text: "<!everyone> look", TimeStamp: "1.13"},
		"mentions both":     {User: ownerID, Channel: channelID, Text: botMention + " and <@USOMEONE>", TimeStamp: "1.10"},
	}
	for name, e := range tests {
		s.Run(name, func() {
			s.send(e)
			s.Empty(s.created)
			s.Empty(s.slack.Posts())
			s.Empty(s.starter.Started())
			s.Equal(0, s.CountRows("run"))
		})
	}
}

func (s *IntakeTestSuite) TestIntake_MentionOfAutopilotStarts() {
	s.request(ownerMessage("1700000200.000200", "<@"+botUserID+"> add a health endpoint"))

	s.Require().Len(s.created, 1)
	s.Equal("add a health endpoint", s.created[0]["title"])
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_StatusCommandShowsTheBoardWithNoControlRoom() {
	for _, text := range []string{"<@" + botUserID + "> status", "Status", "<@" + botUserID + "> status?"} {
		s.Run(text, func() {
			s.boards.shown, s.boards.projects = nil, nil

			s.send(ownerMessage("1700000300.000300", text))

			shown, projects := s.boards.Shown()
			s.Require().Len(shown, 1)
			s.Equal("1700000300.000300", shown[0].TS)
			s.Equal([]config.Project{s.product}, projects)
			s.Empty(s.control.Typed())
			s.Empty(s.created)
		})
	}
}

func (s *IntakeTestSuite) TestIntake_MessageThatOnlyStartsWithStatusGoesToTheControlRoom() {
	s.send(ownerMessage("1700000300.000400", "status of the login work?"))

	shown, _ := s.boards.Shown()
	s.Empty(shown)
	typed := s.control.Typed()
	s.Require().NotEmpty(typed)
	s.Contains(typed[0], "Message (data): status of the login work?")
}

func (s *IntakeTestSuite) TestIntake_NoProfile() {
	s.Require().NoError(os.Remove(filepath.Join(s.repoRoot, "web", "go.mod")))

	s.request(ownerMessage("1700000300.000300", "Add a health endpoint"))

	s.Require().Len(s.created, 1, "the card needs the issue link")
	s.Equal("st-todo", s.created[0]["stateId"])
	s.Equal(1, s.countOps("Comment"))
	s.Equal(0, s.countOps("SetState"))
	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal("1700000300.000300", posts[0].ThreadTS)
	s.Contains(posts[0].Text, "web")
	s.Contains(posts[0].Text, "no usable test profile")
	s.NotContains(posts[0].Text, "api:")
	s.NotContains(posts[0].Blocks, "cancel-run")
	s.Empty(s.starter.Started())
	s.Equal(0, s.CountRows("run"))
}

func (s *IntakeTestSuite) TestIntake_NoProfile_MissingRuntime() {
	s.useTools("uvx")

	s.request(ownerMessage("1700000400.000400", "Add a health endpoint"))

	s.Require().Len(s.slack.Posts(), 1)
	s.Contains(s.slack.Posts()[0].Text, `"go"`)
	s.Empty(s.starter.Started())
}

func (s *IntakeTestSuite) TestIntake_SameMessageTwice() {
	m := ownerMessage("1700000500.000500", "Add a health endpoint")

	s.request(m)
	s.send(m)

	s.Len(s.created, 1)
	s.Len(s.slack.Posts(), 1)
	s.Len(s.starter.Started(), 1)
	s.Equal(1, s.CountRows("run"))
}

func (s *IntakeTestSuite) TestIntake_SameMessageConcurrently() {
	m := ownerMessage("1700000600.000600", "Add a health endpoint")
	s.handler.Message(s.Ctx, &m)
	s.handler.Message(s.Ctx, &m)
	s.handler.Wait()
	ids := s.handedRequests()
	s.Require().Len(ids, 1, "a redelivery waits for the same decision")
	s.Require().NoError(s.decideIssue(ids[0], usecase.IssueDecision{Title: "Add a health endpoint"}))

	s.Len(s.created, 1)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_SameMessageAfterRestart() {
	m := ownerMessage("1700000700.000700", "Add a health endpoint")
	s.request(m)
	s.handler = s.newHandler() // a new process: no memory, only the store

	s.send(m)

	s.Len(s.created, 1)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_LinearFails() {
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"CreateIssue": func(map[string]any) LinearReply { return LinearReply{Status: 503, Body: "down"} },
	})

	s.request(ownerMessage("1700000800.000800", "Add a health endpoint"))

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal("1700000800.000800", posts[0].ThreadTS)
	s.Contains(posts[0].Text, "could not create the issue")
	s.NotContains(posts[0].Text, "down")
	s.Empty(s.starter.Started())
	s.Equal(0, s.CountRows("run"))
}

func (s *IntakeTestSuite) TestIntake_LinearFails_RetryWorksAfterRecovery() {
	fail := true
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"Viewer": func(map[string]any) LinearReply {
			if fail {
				return LinearReply{Status: 503}
			}
			return LinearReply{Data: map[string]any{"viewer": map[string]any{"id": "u1", "name": "K", "organization": map[string]any{"urlKey": "acme"}}}}
		},
	})
	m := ownerMessage("1700000900.000900", "Add a health endpoint")
	s.request(m)
	fail = false

	s.request(m)

	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_StartFails_CardStaysAndErrorIsReturned() {
	s.starter.err = os.ErrPermission

	s.request(ownerMessage("1700001000.001000", "Add a health endpoint"))

	s.Equal(1, s.CountRows("run"))
	s.Len(s.slack.Posts(), 1)
}

func (s *IntakeTestSuite) restart() {
	s.handler = s.newHandler() // a new process: no memory, only the store
}

func (s *IntakeTestSuite) requestRow(ts string) domain.IntakeRequest {
	row, err := repository.NewIntakeRequest(s.DB).Claim(s.Ctx, channelID, ts, s.Clock.Now())
	s.Require().NoError(err)
	return row
}

// plainPosts are the posts without a Cancel button.
func (s *IntakeTestSuite) plainPosts() []SlackPost {
	var out []SlackPost
	for _, p := range s.slack.Posts() {
		if p.Blocks == "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *IntakeTestSuite) noCancelCard() {
	for _, p := range s.slack.Posts() {
		s.NotContains(p.Blocks, "cancel-run")
	}
}

func (s *IntakeTestSuite) TestIntake_RowIsClaimedBeforeTheIssue() {
	var seen domain.IntakeRequest
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"CreateIssue": func(map[string]any) LinearReply {
			seen = s.requestRow("1700001100.001100")
			return LinearReply{Status: 503}
		},
	})

	s.request(ownerMessage("1700001100.001100", "Add a health endpoint"))

	s.Equal(domain.IntakeDeciding, seen.State)
}

func (s *IntakeTestSuite) TestIntake_LinearFails_RestartRetries() {
	fail := true
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"CreateIssue": func(map[string]any) LinearReply {
			if fail {
				return LinearReply{Status: 503}
			}
			s.created = append(s.created, map[string]any{})
			return LinearReply{Data: map[string]any{"issueCreate": map[string]any{"success": true, "issue": map[string]any{
				"id": "iss-1", "identifier": "ACM-7", "title": "t", "url": "https://linear.example/acme/issue/ACM-7", "state": map[string]any{"name": "Todo"},
			}}}}
		},
	})
	m := ownerMessage("1700001200.001200", "Add a health endpoint")
	s.request(m)
	fail = false
	s.restart()

	s.request(m)

	s.Len(s.created, 1)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_CardFails_TellsThreadAndRestartDoesNotDuplicate() {
	s.slack.RejectCards = true
	m := ownerMessage("1700001300.001300", "Add a health endpoint")

	s.request(m)

	s.Len(s.created, 1)
	plain := s.plainPosts()
	s.Require().Len(plain, 1)
	s.Equal(m.TimeStamp, plain[0].ThreadTS)
	s.Contains(plain[0].Text, "ACM-7")
	s.Contains(plain[0].Text, "could not post the card")
	s.Equal(1, s.countOps("Comment"))
	s.noCancelCard()
	s.Empty(s.starter.Started())
	runs, err := s.runs.ListActive(s.Ctx)
	s.Require().NoError(err)
	s.Empty(runs)

	s.slack.RejectCards = false
	s.restart()
	s.send(m)

	s.Len(s.created, 1)
	s.Empty(s.starter.Started())
	s.noCancelCard()
}

func (s *IntakeTestSuite) TestIntake_RunStoreFails_NoCancelCardAndRestartDoesNotDuplicate() {
	s.failRunCreate = true
	m := ownerMessage("1700001400.001400", "Add a health endpoint")

	s.request(m)

	s.Len(s.created, 1)
	plain := s.plainPosts()
	s.Require().Len(plain, 1)
	s.Contains(plain[0].Text, "could not store the run")
	s.Equal(1, s.countOps("Comment"))
	s.noCancelCard()
	s.Empty(s.starter.Started())
	s.Equal(0, s.CountRows("run"))

	s.failRunCreate = false
	s.restart()
	s.send(m)

	s.Len(s.created, 1)
	s.Empty(s.starter.Started())
	s.Equal(0, s.CountRows("run"))
}

func (s *IntakeTestSuite) TestIntake_NoProfile_RestartDoesNotDuplicate() {
	s.Require().NoError(os.Remove(filepath.Join(s.repoRoot, "web", "go.mod")))
	m := ownerMessage("1700001500.001500", "Add a health endpoint")
	s.request(m)
	s.restart()

	s.send(m)

	s.Len(s.created, 1)
	s.Len(s.slack.Posts(), 1)
	s.Equal(1, s.countOps("Comment"))
}

func (s *IntakeTestSuite) TestIntake_ResumesAfterCrashWithIssue() {
	// the process died after the issue was recorded: the row holds the issue, no card, no run
	requests := repository.NewIntakeRequest(s.DB)
	ts := "1700001600.001600"
	_, err := requests.Claim(s.Ctx, channelID, ts, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(requests.SetIssue(s.Ctx, channelID, ts, domain.IntakeIssue{ID: "iss-9", Key: "ACM-9", Title: "Earlier title", URL: "https://linear.example/acme/issue/ACM-9"}, s.Clock.Now()))

	s.send(ownerMessage(ts, "Add a health endpoint"))

	s.Empty(s.created, "the issue exists already")
	s.Equal(0, s.countOps("CreateIssue"))
	s.Require().Len(s.slack.Posts(), 1)
	s.Contains(s.slack.Posts()[0].Blocks, `"value":"ACM-9"`)
	run, err := s.runs.FindByKey(s.Ctx, "ACM-9")
	s.Require().NoError(err)
	s.Equal(s.slack.Posts()[0].TS, run.CardTS)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_ResumesAfterCrashWithRunAndNoCard() {
	ts := "1700001700.001700"
	s.Require().NoError(s.crashAfterRun(ts))

	s.send(ownerMessage(ts, "Add a health endpoint"))

	s.Equal(0, s.countOps("CreateIssue"))
	s.Require().Len(s.slack.Posts(), 1)
	run, err := s.runs.FindByKey(s.Ctx, "ACM-9")
	s.Require().NoError(err)
	s.Equal(s.slack.Posts()[0].TS, run.CardTS)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) crashAfterRun(ts string) error {
	requests := repository.NewIntakeRequest(s.DB)
	if _, err := requests.Claim(s.Ctx, channelID, ts, s.Clock.Now()); err != nil {
		return err
	}
	issue := domain.IntakeIssue{ID: "iss-9", Key: "ACM-9", Title: "Earlier title", URL: "https://linear.example/acme/issue/ACM-9"}
	if err := requests.SetIssue(s.Ctx, channelID, ts, issue, s.Clock.Now()); err != nil {
		return err
	}
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: "ACM-9", Product: "widgets", ChannelID: channelID, RequestTS: ts, ThreadTS: ts, Phase: "todo"}, s.Clock.Now())
	return err
}

func (s *IntakeTestSuite) TestIntake_DescriptionIsPlainMarkdown() {
	text := "<@" + botUserID + "> see <https://example.com/a?b=1|the doc> and <https://example.com/x> &lt;b&gt; <#C1|general>\n```\nunbalanced fence"

	s.request(ownerMessage("1700001800.001800", text))

	s.Require().Len(s.created, 1)
	desc := s.created[0]["description"].(string)
	s.True(strings.HasPrefix(desc, "Slack: https://slack.example/archives/CWIDGETS/p1700001800001800"), desc)
	s.Contains(desc, "the doc")
	s.NotContains(desc, "<https")
	s.NotContains(desc, "|the doc")
	s.Contains(desc, `\<b\>`)
	s.Contains(desc, "unbalanced fence")
}

func (s *IntakeTestSuite) TestIntake_StartedRunGetsTheSeenThenTheWorkingReaction() {
	s.request(ownerMessage("1700000100.000100", "Add a health endpoint"))

	s.Equal([]SlackReaction{
		{Method: "add", Name: slackpost.ReactionSeen, Channel: channelID, TS: "1700000100.000100"},
		{Method: "add", Name: slackpost.ReactionWorking, Channel: channelID, TS: "1700000100.000100"},
	}, s.slack.Reactions())
}

func (s *IntakeTestSuite) TestIntake_ThreadReplyGetsTheSeenReactionBeforeTheControlRoomDecides() {
	s.send(ownerMessage(questionTS, "why does the tribute show only 39 photos?"))

	s.send(threadReply("1700004000.000200", questionTS, "and the videos?"))

	s.Equal([]SlackReaction{
		{Method: "add", Name: slackpost.ReactionSeen, Channel: channelID, TS: questionTS},
		{Method: "add", Name: slackpost.ReactionSeen, Channel: channelID, TS: "1700004000.000200"},
	}, s.slack.Reactions())
	s.Empty(s.slack.Posts())
}

func threadReply(ts, threadTS, text string) slackevents.MessageEvent {
	e := ownerMessage(ts, text)
	e.ThreadTimeStamp = threadTS
	return e
}

func (s *IntakeTestSuite) TestIntake_RetryReply_RevivesTheStuckRun() {
	s.request(ownerMessage("1700001000.001000", "Add a health endpoint"))

	s.send(threadReply("1700001000.002000", "1700001000.001000", " Retry "))

	revived := s.starter.Revived()
	s.Require().Len(revived, 1)
	s.Equal(domain.IssueKey("ACM-7"), revived[0].Run.IssueKey)
	s.Equal("widgets", revived[0].Product.SlackChannel)
	s.Zero(s.replies.Count())
}

func (s *IntakeTestSuite) TestIntake_RetryReplyWhileTheSessionLives_GoesToTheAsks() {
	s.request(ownerMessage("1700001000.001000", "Add a health endpoint"))
	s.starter.live = true

	s.send(threadReply("1700001000.002000", "1700001000.001000", "retry"))

	s.Empty(s.starter.Revived())
	s.Equal(1, s.replies.Count())
}

func (s *IntakeTestSuite) TestIntake_OtherThreadReply_RevivesNothing() {
	s.request(ownerMessage("1700001000.001000", "Add a health endpoint"))

	s.send(threadReply("1700001000.002000", "1700001000.001000", "please retry later"))

	s.Empty(s.starter.Revived())
	s.Equal(1, s.replies.Count())
}

func (s *IntakeTestSuite) TestIntake_RetryReplyOnAnEndedRun_RequiresIntentDecision() {
	s.endedRunReply("retry")

	s.Empty(s.starter.Revived())
	s.Zero(s.replies.Count())
	s.Len(s.starter.Started(), 1)
	s.Len(s.handedRequests(), 2)
}

const testThreadTS = "1700003000.000100"

// testable gives the repos a test key, so a test command can start them.
func (s *IntakeTestSuite) testable(repos ...string) {
	for n, r := range s.product.Repos {
		for _, name := range repos {
			if r.Name == name {
				s.product.Repos[n].Test = config.RepoTest{Start: "make up", Stop: "make down", URL: "http://127.0.0.1:1"}
			}
		}
	}
	s.handler = s.newHandler()
}

// onBugIssue keeps the description of the created issue and every new one, as Linear does.
func (s *IntakeTestSuite) onBugIssue() *[]string {
	var descriptions []string
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"IssueByKey": func(map[string]any) LinearReply {
			description := s.created[len(s.created)-1]["description"].(string)
			if len(descriptions) > 0 {
				description = descriptions[len(descriptions)-1]
			}
			return LinearReply{Data: map[string]any{"issue": map[string]any{
				"id": "iss-1", "identifier": "ACM-7", "title": "t", "url": "https://linear.example/acme/issue/ACM-7",
				"branchName": "me/acm-7-t", "state": map[string]any{"name": "Todo"}, "description": description,
			}}}
		},
		"SetDescription": func(vars map[string]any) LinearReply {
			descriptions = append(descriptions, vars["description"].(string))
			return LinearReply{Data: map[string]any{"issueUpdate": map[string]any{"success": true}}}
		},
	})
	return &descriptions
}

func (s *IntakeTestSuite) TestIntake_TestCommand_StartsTheDefaultBranchTestAndCreatesNoIssue() {
	s.testable("web")

	s.send(ownerMessage(testThreadTS, "Test"))

	started := s.tests.Started()
	s.Require().Len(started, 1)
	s.Equal(usecase.MainTest{ChannelID: channelID, ThreadTS: testThreadTS, Repo: s.product.Repos[1]}, started[0])
	s.Empty(s.created)
	s.Empty(s.starter.Started())
	s.Equal(domain.IntakeTesting, s.requestRow(testThreadTS).State)
}

func (s *IntakeTestSuite) TestIntake_TestCommandTwice_StartsOneTest() {
	s.testable("web")

	s.send(ownerMessage(testThreadTS, "test"))
	s.restart()
	s.send(ownerMessage(testThreadTS, "test"))

	s.Len(s.tests.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_ReplaceButtonOfABusyTestCommand_StopsTheRunningTestAndStartsThisOne() {
	s.testable("web")
	s.tests.busy = true
	s.send(ownerMessage(testThreadTS, "test"))
	s.Require().Equal(domain.IntakeRefused, s.requestRow(testThreadTS).State)

	s.Require().NoError(s.intake.ReplaceMainTest(s.Ctx, controllerslack.ReplaceMainTestClick{ThreadTS: testThreadTS, Repo: "web", ChannelID: channelID}))

	s.Equal([]string{"current"}, s.tests.Stopped())
	started := s.tests.Started()
	s.Require().Len(started, 1)
	s.Equal(usecase.MainTest{ChannelID: channelID, ThreadTS: testThreadTS, Repo: s.product.Repos[1]}, started[0])
	s.Equal(domain.IntakeTesting, s.requestRow(testThreadTS).State)
}

// liveRun starts firstKey from a top-level message with a testable web repo and ends its run, as a live run is.
func (s *IntakeTestSuite) liveRun() {
	s.testable("web")
	state := "started"
	s.onIssues(&state)
	s.request(ownerMessage(waitTS, "Add a health endpoint"))
	s.Require().NoError(s.decideErr)
	s.Require().NoError(s.runs.End(s.Ctx, firstKey, s.Clock.Now()))
}

func (s *IntakeTestSuite) TestIntake_TestButtonOfALiveRun_StartsTheDefaultBranchTestInItsThread() {
	s.liveRun()

	s.Require().NoError(s.intake.StartMainTest(s.Ctx, controllerslack.ReplaceMainTestClick{ThreadTS: waitTS, Repo: "web", ChannelID: channelID}))

	started := s.tests.Started()
	s.Require().Len(started, 1)
	s.Equal(usecase.MainTest{ChannelID: channelID, ThreadTS: waitTS, Repo: s.product.Repos[1]}, started[0])
	s.Empty(s.tests.Stopped())
}

func (s *IntakeTestSuite) TestIntake_TestButtonOfALiveRunOnABusyDevice_ReplaceStartsIt() {
	s.liveRun()
	s.tests.busy = true
	s.Require().NoError(s.intake.StartMainTest(s.Ctx, controllerslack.ReplaceMainTestClick{ThreadTS: waitTS, Repo: "web", ChannelID: channelID}))
	s.Require().Empty(s.tests.Started())

	s.Require().NoError(s.intake.ReplaceMainTest(s.Ctx, controllerslack.ReplaceMainTestClick{ThreadTS: waitTS, Repo: "web", ChannelID: channelID}))

	s.Equal([]string{"current"}, s.tests.Stopped())
	s.Len(s.tests.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_TestButtonOfAnActiveRun_StartsNothing() {
	s.testable("web")
	state := "started"
	s.onIssues(&state)
	s.request(ownerMessage(waitTS, "Add a health endpoint"))

	s.Require().NoError(s.intake.StartMainTest(s.Ctx, controllerslack.ReplaceMainTestClick{ThreadTS: waitTS, Repo: "web", ChannelID: channelID}))

	s.Empty(s.tests.Started())
}

func (s *IntakeTestSuite) TestIntake_ReplaceButtonOfAStartedTestCommand_StopsNothing() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))

	s.Require().NoError(s.intake.ReplaceMainTest(s.Ctx, controllerslack.ReplaceMainTestClick{ThreadTS: testThreadTS, Repo: "web", ChannelID: channelID}))

	s.Empty(s.tests.Stopped())
	s.Len(s.tests.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_TestCommandWithTwoTestableRepos_AsksForTheRepoAndStartsNothing() {
	s.testable("api", "web")

	s.send(ownerMessage(testThreadTS, "test"))

	s.Empty(s.tests.Started())
	s.Empty(s.created)
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Contains(posts[0].Text, "test api or test web")
	s.Equal(domain.IntakeRefused, s.requestRow(testThreadTS).State)
}

func (s *IntakeTestSuite) TestIntake_TestCommandNamingARepo_TestsThatRepo() {
	s.testable("api", "web")

	s.send(ownerMessage(testThreadTS, "test api"))

	started := s.tests.Started()
	s.Require().Len(started, 1)
	s.Equal("api", started[0].Repo.Name)
}

func (s *IntakeTestSuite) TestIntake_TestCommandOfARepoWithoutTest_StartsNothing() {
	s.testable("web")

	s.send(ownerMessage(testThreadTS, "test api"))

	s.Empty(s.tests.Started())
	s.Contains(s.plainPosts()[0].Text, "repo api has no test key")
}

func (s *IntakeTestSuite) TestIntake_TestFollowedByOtherWords_GoesToTheControlRoom() {
	s.testable("web")

	s.send(ownerMessage(testThreadTS, "test the login page on mobile"))

	s.Empty(s.tests.Started())
	s.Empty(s.created)
	s.Len(s.handedRequests(), 1)
}

var replyIDPattern = regexp.MustCompile(`^autopilot test reply (\d+) `)

// handedReplies are the ids of the test thread replies typed into the control room, in order.
func (s *IntakeTestSuite) handedReplies() []int64 {
	if s.queue != nil {
		for {
			ctx, cancel := context.WithTimeout(s.Ctx, 20*time.Millisecond)
			line, err := s.queue.Take(ctx)
			cancel()
			if err != nil { break }
			s.Require().NoError(s.control.Type(s.Ctx, "control", line))
		}
	}
	var ids []int64
	for _, line := range s.control.Typed() {
		if found := replyIDPattern.FindStringSubmatch(line); found != nil {
			id, err := strconv.ParseInt(found[1], 10, 64)
			s.Require().NoError(err)
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *IntakeTestSuite) TestIntake_TestThreadReply_GoesToTheControlRoomAndFilesNothing() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))

	s.send(threadReply("1700003000.000200", testThreadTS, "what does   it mean?"))

	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	s.Contains(typed[0], "in the test of web")
	s.Contains(typed[0], "autopilot test-answer")
	s.Contains(typed[0], "autopilot test-bug")
	s.True(strings.HasSuffix(typed[0], "Message (data): what does it mean?"), typed[0])
	s.Equal("\r", typed[1])
	s.Empty(s.created)
	s.Len(s.plainPosts(), 2)
	s.Zero(s.replies.Count())
}

func (s *IntakeTestSuite) TestIntake_ReplyInTheThreadOfATestThatRanAlready_IsATestReply() {
	s.testable("web")
	s.onBugIssue()
	s.tests.busy = true
	s.send(ownerMessage(testThreadTS, "test"))

	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))

	ids := s.handedReplies()
	s.Require().Len(ids, 1)
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[0], usecase.TestBugDecision{Summary: "Login button does nothing", Why: "it has no click handler"}))
	s.Len(s.created, 1)
	s.Require().Len(s.bugCards(), 1)
	s.Equal(testThreadTS, s.bugCards()[0].ThreadTS)
}

func (s *IntakeTestSuite) TestIntake_ReopenOfAThreadReply_HandsItOverAgain() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))
	s.slack.Messages = map[string]string{channelID + "|1700003000.000200": "The login button does nothing"}

	s.Require().NoError(s.intake.ReopenRequest(s.Ctx, "https://acme.slack.com/archives/"+channelID+"/p1700003000000200?thread_ts="+testThreadTS+"&cid="+channelID))

	s.Require().Len(s.handedReplies(), 1)
	s.Empty(s.handedRequests())
	typed := s.control.Typed()
	s.True(strings.HasSuffix(typed[len(typed)-2], "Message (data): The login button does nothing"), typed[len(typed)-2])
}

func (s *IntakeTestSuite) TestIntake_AnsweredTestReply_PostsTheAnswerInTheThreadAndFilesNoBug() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "what does it mean?"))
	ids := s.handedReplies()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.AnswerTestReply(s.Ctx, ids[0], "This device has no voice model."))

	posts := s.plainPosts()
	s.Require().Len(posts, 3)
	s.Equal(testThreadTS, posts[2].ThreadTS)
	s.Equal("This device has no voice model.", posts[2].Text)
	s.Empty(s.created)
	s.Require().NoError(s.intake.AnswerTestReply(s.Ctx, ids[0], "again"))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[0], usecase.TestBugDecision{Summary: "a bug", Why: "a reason"}))
	s.Len(s.plainPosts(), 3)
}

func (s *IntakeTestSuite) TestIntake_BugReplies_MakeOneIssueThatHoldsEveryBugAndSayWhy() {
	s.testable("web")
	descriptions := s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))
	s.send(threadReply("1700003000.000300", testThreadTS, "The footer overlaps the form"))
	ids := s.handedReplies()
	s.Require().Len(ids, 2)

	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[0], usecase.TestBugDecision{Summary: "Login button does nothing", Why: "the button has no click handler."}))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[1], usecase.TestBugDecision{Summary: "Footer covers the form", Why: "the footer is fixed over the form"}))

	s.Require().Len(s.created, 1)
	s.Equal("Bugs found testing web on main", s.created[0]["title"])
	s.Contains(s.created[0]["description"], "## Bug 1")
	s.Contains(s.created[0]["description"], "The login button does nothing")
	s.Require().Len(*descriptions, 1)
	s.Contains((*descriptions)[0], "## Bug 1")
	s.Contains((*descriptions)[0], "## Bug 2")
	s.Contains((*descriptions)[0], "The footer overlaps the form")
	s.Len(s.plainPosts(), 5)
	cards := s.bugCards()
	s.Require().Len(cards, 2)
	s.Equal("Bug 1 added to ACM-7: Login button does nothing. Why it is a bug: the button has no click handler.", cards[0].Text)
	s.Equal("Bug 2 added to ACM-7: Footer covers the form. Why it is a bug: the footer is fixed over the form.", cards[1].Text)
	s.Equal(testThreadTS, cards[1].ThreadTS)
	s.Contains(cards[1].Blocks, slackpost.FixBugsAction)
	s.Contains(cards[1].Blocks, slackpost.CancelBugsAction)
	s.Contains(cards[1].Blocks, testThreadTS+" ACM-7")
	s.Zero(s.replies.Count())
	s.Empty(s.starter.Started())
	row := s.requestRow(testThreadTS)
	s.Equal("ACM-7", row.Issue.Key)
	s.Equal("web", row.TestRepo)
}

func (s *IntakeTestSuite) TestIntake_TestReplyWithoutAControlRoom_TellsTheThreadAndFilesNothing() {
	s.testable("web")
	s.control.err = errors.New("no session named auto main")
	s.send(ownerMessage(testThreadTS, "test"))

	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))

	posts := s.plainPosts()
	s.Require().Len(posts, 3)
	s.Contains(posts[2].Text, "I kept your message")
	s.Empty(s.created)
	s.control.err = nil
	s.intake.Remind(s.Ctx)
	s.Require().Len(s.handedReplies(), 1)
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[0], usecase.TestBugDecision{Summary: "a bug", Why: "a reason"}))
}

func (s *IntakeTestSuite) TestIntake_TestReplyWithAFile_GivesTheControlRoomTheFile() {
	s.testable("web")
	png := []byte("\x89PNG\r\n\x1a\nscreenshot")
	link := s.slack.AddFile("image.png", png)
	s.send(ownerMessage(testThreadTS, "test"))
	reply := fileMessage("1700003000.000200", "what does it mean?", slack.File{Name: "image.png", Mimetype: "image/png", URLPrivateDownload: link})
	reply.ThreadTimeStamp = testThreadTS

	s.send(reply)

	ids := s.handedReplies()
	s.Require().Len(ids, 1)
	path := filepath.Join(s.filesDir, strconv.FormatInt(ids[0], 10), "1-image.png")
	s.Contains(s.control.Typed()[0], "attached files: "+path)
	content, err := os.ReadFile(path)
	s.Require().NoError(err)
	s.Equal(png, content)
	s.Require().NoError(s.intake.AnswerTestReply(s.Ctx, ids[0], "It means no voice model."))
	s.NoFileExists(path)
}

func (s *IntakeTestSuite) TestIntake_FixReply_StopsTheTestAndStartsARunOnTheBugIssueInTheThread() {
	s.testable("web")
	s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[0], usecase.TestBugDecision{Summary: "Login button does nothing", Why: "the button has no click handler"}))

	s.send(threadReply("1700003000.000300", testThreadTS, " Fix "))

	s.Equal([]string{testThreadTS + " web"}, s.tests.Stopped())
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey("ACM-7"), started[0].Run.IssueKey)
	s.Equal(testThreadTS, started[0].Run.RequestTS)
	s.Equal(testThreadTS, started[0].Run.ThreadTS)
	s.Equal(domain.IntakeDone, s.requestRow(testThreadTS).State)

	s.send(threadReply("1700003000.000400", testThreadTS, "also check the logout"))

	s.Zero(s.replies.Count())
	s.Len(s.created, 1)
	s.Len(s.handedReplies(), 2, "late test reports must enter durable classification for the same task")
}

// prevents board polling from stealing a bug issue before its test thread approves Fix.
func (s *IntakeTestSuite) TestIntake_BoardStartKeepsBugIssueInItsOwnerTest() {
	s.fileOneBug()
	s.linear.On("IssueByKey", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{
			"id": "iss-1", "identifier": "ACM-7", "title": "Test bugs", "url": "https://linear.example/acme/issue/ACM-7",
			"project": map[string]any{"name": "widgets"}, "state": map[string]any{"name": "Todo"},
		}}}
	})

	err := s.intake.StartIssue(s.Ctx, "ACM-7")

	s.Require().Error(err)
	s.Empty(s.starter.Started())
	s.Empty(s.tests.Stopped())
	s.Equal(domain.IntakeIssued, s.requestRow(testThreadTS).State)
	s.send(threadReply("1700003000.000300", testThreadTS, "fix"))
	s.Require().Len(s.starter.Started(), 1)
	s.Equal(testThreadTS, s.starter.Started()[0].Run.ThreadTS)
}

// prevents a split-thread run from swallowing Fix and leaving every report card actionable.
func (s *IntakeTestSuite) TestIntake_FixRecoversSplitThreadRunAndClosesEveryCard() {
	s.testable("web")
	s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	for n, text := range []string{"Walking fails", "Hands move to the wrong place", "Kitchen exit blocks the player", "Menu hides the player"} {
		ts := fmt.Sprintf("1700003000.00020%d", n)
		s.send(threadReply(ts, testThreadTS, text))
		ids := s.handedReplies()
		s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[len(ids)-1], usecase.TestBugDecision{Summary: text, Why: "The player must remain usable"}))
	}
	const otherThread = "1700003000.000250"
	run, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: "ACM-7", Product: "widgets", ChannelID: channelID, RequestTS: otherThread, ThreadTS: otherThread, Phase: "implementing"}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.SetCardTS(s.Ctx, run.IssueKey, "run-card", s.Clock.Now()))
	before, err := s.runs.FindByKey(s.Ctx, run.IssueKey)
	s.Require().NoError(err)
	reqs := repository.NewIntakeRequest(s.DB)
	req := s.requestRow(testThreadTS)
	req.FixRequested = domain.FixExplicit
	s.Require().NoError(reqs.SetFixRequested(s.Ctx, req, s.Clock.Now()))
	s.Require().NoError(reqs.SetState(s.Ctx, channelID, testThreadTS, domain.IntakeFailed, s.Clock.Now()))

	s.restart()
	cards := usecase.NewCardReconciliation(usecase.CardReconciliationData{Runs: s.runs, TestFix: s.intake.ReconcileTestFix, Now: s.Clock.Now})
	handler := socket.NewCardReconciliationHandler(cards)
	diagnostic := handler(s.Ctx, socket.Request{Key: "ACM-7", Text: "diagnose"})
	s.Require().Equal(socket.CodeOK, diagnostic.Code, diagnostic.Error)
	s.Contains(diagnostic.Output, "4 stored report cards")
	result := handler(s.Ctx, socket.Request{Key: "ACM-7"})
	s.Require().Equal(socket.CodeOK, result.Code, result.Error)

	s.Equal(domain.IntakeDone, s.requestRow(testThreadTS).State)
	s.Equal(domain.FixNone, s.requestRow(testThreadTS).FixRequested)
	s.Empty(s.starter.Started())
	after, err := s.runs.FindByKey(s.Ctx, run.IssueKey)
	s.Require().NoError(err)
	s.Equal(before, after, "recovery must preserve the active run and its workers")
	s.Require().Len(s.slack.Updates(), 4)
	for _, update := range s.slack.Updates() {
		s.NotContains(update.Blocks, slackpost.FixBugsAction)
		s.NotContains(update.Blocks, slackpost.CancelBugsAction)
	}
	s.intake.Remind(s.Ctx)
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.send(threadReply("1700003000.000400", testThreadTS, "Fix"))
	s.Len(s.slack.Updates(), 4)
	s.Equal(1, s.CountRows("run"))
	diagnostic = handler(s.Ctx, socket.Request{Key: "ACM-7", Text: "diagnose"})
	s.Require().Equal(socket.CodeOK, diagnostic.Code, diagnostic.Error)
	s.Equal(4, strings.Count(diagnostic.Output, "pending=false"))
	s.NotContains(diagnostic.Output, `"type":"actions"`)
	dir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "tf")
	s.Require().NoError(err)
	defer func() { s.Require().NoError(os.RemoveAll(dir)) }()
	sockPath := filepath.Join(dir, "s")
	mux := socket.NewMux()
	mux.Register(socket.VerbCardsReconcile, handler)
	server, err := socket.NewServer(sockPath, mux)
	s.Require().NoError(err)
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	defer func() { cancel(); s.Require().NoError(<-done) }()
	for _, harness := range []string{"claude", "opencode", "antigravity"} {
		env := cli.Env{Getenv: func(key string) string {
			if key == "AUTOPILOT_SOCKET" { return sockPath }
			if key == "AUTOPILOT_HARNESS" { return harness }
			return ""
		}, Getwd: func() (string, error) { return s.repoRoot, nil }}
		for _, args := range [][]string{{"cards-reconcile", "ACM-7"}, {"cards-reconcile", "ACM-7", "--diagnose"}} {
			var out, errOut bytes.Buffer
			code := cli.Run(args, env, &out, &errOut)
			s.Require().Equal(cli.ExitOK, code, errOut.String())
			if len(args) == 3 {
				s.Equal(4, strings.Count(out.String(), "pending=false"))
				s.NotContains(out.String(), `"type":"actions"`)
			}
			s.T().Logf("%s native %s: %s", harness, strings.Join(args, " "), strings.TrimSpace(out.String()))
		}
	}
}

// prevents an auto-fix bug from queueing model-only planning behind the owner's still running test.
func (s *IntakeTestSuite) TestIntake_BugOfAnAutoFixProject_StartsPlanningAtOnceWhileTheOwnerTestRuns() {
	s.product.AutoFix = true
	s.testable("web")
	s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))

	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[0], usecase.TestBugDecision{Summary: "Login button does nothing", Why: "the button has no click handler"}))

	s.Empty(s.tests.Stopped(), "auto fix must keep the owner's test running")
	started := s.starter.Started()
	s.Require().Len(started, 1, "the fix run must start at once, in planning, while the owner's test runs")
	s.Equal(domain.IssueKey("ACM-7"), started[0].Run.IssueKey)
	s.Equal(testThreadTS, started[0].Run.ThreadTS)
	s.Equal(domain.IntakeDone, s.requestRow(testThreadTS).State)
	cards := s.bugCards()
	s.Require().Len(cards, 1)
	updates := s.slack.Updates()
	s.Require().Len(updates, 1)
	s.Equal(cards[0].TS, updates[0].TS)
	s.Contains(updates[0].Blocks, "Auto fix")
	s.NotContains(updates[0].Blocks, slackpost.FixBugsAction)

	s.send(threadReply("1700003000.000300", testThreadTS, "The menu hides the player"))
	ids := s.handedReplies()
	s.Require().Len(ids, 2, "a later report of the running test must reach the control room")
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[1], usecase.TestBugDecision{Summary: "Menu hides the player", Why: "the player must remain visible"}))

	s.Len(s.created, 1, "the later report joins the same task")
	s.Len(s.starter.Started(), 1, "the later report must not start a second run")
	s.Require().Len(s.starter.wakes, 1)
	s.Contains(s.starter.wakes[0], "p1700003000000300")
	s.Empty(s.tests.Stopped())
}

// prevents late test reports from disappearing after Fix or bypassing same-run scope revision.
func (s *IntakeTestSuite) TestIntake_LateTestBugUpdatesExistingTaskAndRevisesSameRun() {
	s.fileOneBug()
	s.send(threadReply("1700003000.000300", testThreadTS, "fix"))
	before, err := s.runs.FindByKey(s.Ctx, "ACM-7")
	s.Require().NoError(err)
	s.send(threadReply("1700003000.000400", testThreadTS, "The menu hides the player"))
	ids := s.handedReplies()
	s.Require().Len(ids, 2)

	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[1], usecase.TestBugDecision{Summary: "Menu hides the player", Why: "The player must remain visible"}))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[1], usecase.TestBugDecision{Summary: "Menu hides the player", Why: "The player must remain visible"}))

	s.Len(s.created, 1)
	s.Len(s.starter.Started(), 1)
	s.Require().Len(s.starter.wakes, 1)
	s.Contains(s.starter.wakes[0], "p1700003000000400")
	s.Contains(s.starter.wakes[0], "scope")
	s.Contains(s.starter.wakes[0], "same")
	after, err := s.runs.FindByKey(s.Ctx, "ACM-7")
	s.Require().NoError(err)
	s.Equal(before, after)
	s.Len(s.slack.Updates(), 2)
}

// prevents queued Fix from leaving accepted cards clickable while another report awaits classification.
func (s *IntakeTestSuite) TestIntake_QueuedFixClosesAcceptedCardsBeforeRunCreation() {
	s.fileOneBug()
	s.send(threadReply("1700003000.000250", testThreadTS, "The footer covers Submit"))

	s.send(threadReply("1700003000.000300", testThreadTS, "fix"))

	s.Empty(s.starter.Started())
	s.Empty(s.tests.Stopped())
	s.Require().Len(s.slack.Updates(), 1)
	s.Contains(s.slack.Updates()[0].Blocks, "Fix accepted")
	s.Equal(domain.FixExplicit, s.requestRow(testThreadTS).FixRequested)
}

// prevents simultaneous Fix messages from creating duplicate runs or leaving report controls active.
func (s *IntakeTestSuite) TestIntake_ConcurrentFixKeepsOneRunAndOneTestStop() {
	s.fileOneBug()
	var wg sync.WaitGroup
	failures := make(chan error, 8)
	for n := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failures <- s.intake.ThreadReply(s.Ctx, controllerslack.Message{ChannelID: channelID, TS: fmt.Sprintf("1700003000.00030%d", n), ThreadTS: testThreadTS, Text: "Fix", UserID: ownerID})
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures { s.Require().NoError(err) }
	s.Len(s.starter.Started(), 1)
	s.Len(s.tests.Stopped(), 1)
	s.Len(s.slack.Updates(), 1)
	s.Equal(1, s.CountRows("run"))
}

// prevents one failed Slack update from blocking other closures or losing its durable retry after restart.
func (s *IntakeTestSuite) TestIntake_FailedCardCloseRetriesOnlyPendingCardsAfterRestart() {
	s.fileOneBug()
	s.send(threadReply("1700003000.000250", testThreadTS, "The footer covers Submit"))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[1], usecase.TestBugDecision{Summary: "Footer covers Submit", Why: "Submit must remain usable"}))
	first := s.bugCards()[0]
	s.recoverySlack = &recoverySlack{closeFailureTS: first.TS, failure: errors.New("synthetic card update failure")}
	s.restart()

	s.send(threadReply("1700003000.000300", testThreadTS, "Fix"))

	s.Require().Len(s.slack.Updates(), 1, "the second card must close despite the first card failure")
	s.NotEqual(first.TS, s.slack.Updates()[0].TS)
	s.Equal(domain.FixExplicit, s.requestRow(testThreadTS).FixRequested)
	s.Empty(s.starter.Started())
	s.recoverySlack.closeFailureTS = ""
	s.restart()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.Require().Len(s.slack.Updates(), 2)
	s.Equal(first.TS, s.slack.Updates()[1].TS)
	s.Equal(domain.FixNone, s.requestRow(testThreadTS).FixRequested)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_BugOfAProjectWithoutAutoFix_WaitsForTheFixClick() {
	s.fileOneBug()

	s.Empty(s.tests.Stopped())
	s.Empty(s.starter.Started())
	s.Empty(s.slack.Updates())
}

func (s *IntakeTestSuite) TestIntake_BugFiledAfterFix_PreservesTheSecondFindingBeforeStarting() {
	s.testable("web")
	s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))
	s.send(threadReply("1700003000.000300", testThreadTS, "The footer overlaps the form"))
	ids := s.handedReplies()
	s.Require().Len(ids, 2)
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[0], usecase.TestBugDecision{Summary: "Login button does nothing", Why: "the button has no click handler"}))
	s.send(threadReply("1700003000.000400", testThreadTS, "fix"))

	err := s.intake.FileTestBug(s.Ctx, ids[1], usecase.TestBugDecision{Summary: "Footer covers the form", Why: "the footer is fixed over the form"})

	s.Require().NoError(err)
	s.Len(s.starter.Started(), 1)
	s.Equal(domain.IntakeDone, s.requestRow(testThreadTS).State)
}

func (s *IntakeTestSuite) pendingBatch(harness string) {
	s.product.AutoFix = true
	s.testable("web")
	room := &queuedRoom{status: "active", screen: screenWithInput("")}
	if harness == "opencode" { room.screen = "┃  Build  test-model\n┃  >\n" }
	s.queue = usecase.NewControlQueue(usecase.ControlQueueData{
		AgtermWorkspace: "acme", Sessions: room,
		Projects: priorities{"widgets": domain.ProjectNormal}, Now: s.Clock.Now,
	})
	s.handler = s.newHandler()
	descriptions := s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.Require().NoError(s.intake.ThreadReply(s.Ctx, controllerslack.Message{ChannelID: channelID, TS: "1700003000.000200", ThreadTS: testThreadTS, Text: "The login button does nothing\nafter I enter valid credentials."}))
	s.send(threadReply("1700003000.000300", testThreadTS, "What does the preview label mean?"))
	s.send(threadReply("1700003000.000400", testThreadTS, "The footer overlaps the form\nand hides Submit."))
	ids := s.handedReplies()
	s.Require().Len(ids, 3)
	s.Require().Len(s.plainPosts(), 4, "the test request and every reply need a prompt written acknowledgement")
	s.Empty(room.lines(), "both native harnesses take messages through the inbox")
	s.send(threadReply("1700003000.000500", testThreadTS, "FIX"))
	for _, p := range s.plainPosts() { s.NotContains(p.Text, "No bug yet") }
	s.Empty(s.starter.Started())
	result := socket.NewTestBugHandler(s.intake)(s.Ctx, socket.Request{ID: ids[0], Text: "Login is inert", Body: "Valid login must submit", Say: "I recorded the login failure."})
	s.Require().Equal(socket.CodeOK, result.Code, result.Error)
	s.Empty(s.starter.Started(), "the whole pending batch must resolve first")
	s.Empty(s.tests.Stopped())
	foundAcceptedCard := false
	for _, post := range s.slack.Posts() {
		if !strings.Contains(post.Text, "Login is inert") || post.Blocks == "" { continue }
		var blocks []struct { Type string `json:"type"` }
		s.Require().NoError(json.Unmarshal([]byte(post.Blocks), &blocks))
		for _, block := range blocks { s.NotEqual("actions", block.Type) }
		foundAcceptedCard = true
	}
	s.True(foundAcceptedCard, "cards added after queued Fix must start without controls")
	result = socket.NewTestAnswerHandler(s.intake)(s.Ctx, socket.Request{ID: ids[1], Text: "Preview shows unpublished changes."})
	s.Require().Equal(socket.CodeOK, result.Code, result.Error)
	s.Empty(s.starter.Started())
	result = socket.NewTestBugHandler(s.intake)(s.Ctx, socket.Request{ID: ids[2], Text: "Footer hides Submit", Body: "Submit must remain reachable", Say: "I recorded the covered Submit button."})
	s.Require().Equal(socket.CodeOK, result.Code, result.Error)
	s.Require().Len(*descriptions, 1)
	desc := (*descriptions)[0]
	for _, text := range []string{"## Bug 1", "## Bug 2", "> after I enter valid credentials.", "> and hides Submit.", "p1700003000000200", "p1700003000000400"} { s.Contains(desc, text) }
	s.NotContains(desc, "preview label")
	s.Len(s.created, 1)
	s.Len(s.starter.Started(), 1)
	s.Equal([]string{fmt.Sprintf("%s web", testThreadTS)}, s.tests.Stopped())
}

func (s *IntakeTestSuite) TestIntake_PendingBatchClaude() { s.pendingBatch("claude") }

func (s *IntakeTestSuite) TestIntake_PendingBatchOpenCode() { s.pendingBatch("opencode") }

func (s *IntakeTestSuite) TestIntake_PendingBatchAntigravity() { s.pendingBatch("antigravity") }

func (s *IntakeTestSuite) TestIntake_PendingBatchRestartAndDuplicateDelivery() {
	s.product.AutoFix = true
	s.testable("web")
	descriptions := s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	first := threadReply("1700003000.000200", testThreadTS, "The login button does nothing")
	second := threadReply("1700003000.000300", testThreadTS, "The footer overlaps the form")
	fix := threadReply("1700003000.000400", testThreadTS, "fix")
	s.send(first)
	s.send(second)
	s.send(fix)
	ids := s.handedReplies()
	s.Require().Len(ids, 2)
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[0], usecase.TestBugDecision{Summary: "Login fails", Why: "Login must work", Say: "I recorded the login failure."}))
	s.Require().Empty(s.starter.Started())
	posts := len(s.slack.Posts())
	s.slack.Messages = map[string]string{
		fmt.Sprintf("%s|%s", channelID, first.TimeStamp): first.Text,
		fmt.Sprintf("%s|%s", channelID, second.TimeStamp): second.Text,
		fmt.Sprintf("%s|%s", channelID, fix.TimeStamp): fix.Text,
	}
	s.restart()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.send(first)
	s.send(second)
	s.send(fix)
	s.Len(s.slack.Posts(), posts, "replay must not repeat acknowledgements or filed findings")
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[1], usecase.TestBugDecision{Summary: "Footer overlaps", Why: "Form must remain visible", Say: "I recorded the form overlap."}))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[1], usecase.TestBugDecision{Summary: "Footer overlaps", Why: "Form must remain visible"}))
	s.Len(s.created, 1)
	s.Len(*descriptions, 1)
	s.Len(s.starter.Started(), 1)
	posts = len(s.slack.Posts())
	s.restart()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.send(first)
	s.send(second)
	s.send(fix)
	s.Len(s.slack.Posts(), posts)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_AutoFixKeepsTheOwnerTestAvailable() {
	s.product.AutoFix = true
	s.fileOneBug()
	s.Empty(s.tests.Stopped(), "a bug alone does not authorize ending an owner test")
}

func (s *IntakeTestSuite) TestIntake_PendingFixWaitsForStartingTestAndRetriesWithoutAnotherClick() {
	s.fileOneBug()
	s.tests.stopErr = usecase.ErrTestStarting
	s.send(threadReply("1700003000.000300", testThreadTS, "fix"))
	s.Empty(s.starter.Started())
	s.tests.stopErr = nil
	s.restart()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.intake.Remind(s.Ctx)
	s.intake.Remind(s.Ctx)
	s.Len(s.starter.Started(), 1)
	s.Len(s.tests.Stopped(), 1)
}

func (s *IntakeTestSuite) TestIntake_QuestionsThenFixAskProductClarificationWithoutMutation() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "What does preview mean?"))
	s.send(threadReply("1700003000.000300", testThreadTS, "fix"))
	s.Require().NoError(s.intake.AnswerTestReply(s.Ctx, s.handedReplies()[0], "Preview shows unpublished changes."))
	s.Empty(s.created)
	s.Empty(s.tests.Stopped())
	s.Empty(s.starter.Started())
	posts := s.plainPosts()
	s.Require().NotEmpty(posts)
	s.Contains(posts[len(posts)-1].Text, "What should change")
	for _, p := range posts { s.NotContains(p.Text, "No bug yet") }
}

func (s *IntakeTestSuite) TestIntake_PendingFixAndUnprocessedReportSurviveTheRecoveryWindow() {
	s.testable("web")
	descriptions := s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))
	second := controllerslack.Message{ChannelID: channelID, TS: "1700003000.000300", ThreadTS: testThreadTS, Text: "The footer covers Submit"}
	s.Require().NoError(s.intake.Keep(s.Ctx, second))
	s.send(threadReply("1700003000.000400", testThreadTS, "fix"))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[0], usecase.TestBugDecision{Summary: "Login fails", Why: "Login must work"}))
	s.Empty(s.starter.Started(), "a received report must hold Fix even before classification starts")
	s.slack.Messages = map[string]string{fmt.Sprintf("%s|%s", channelID, second.TS): second.Text}
	s.Clock.Advance(48 * time.Hour)
	s.restart()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	ids := s.handedReplies()
	s.Require().Len(ids, 2)
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[1], usecase.TestBugDecision{Summary: "Footer covers Submit", Why: "Submit must remain visible"}))
	s.Len(*descriptions, 1)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_FailedAnswerDeliveryRecoversWithoutAnotherClassification() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "What does preview mean?"))
	id := s.handedReplies()[0]
	s.send(threadReply("1700003000.000300", testThreadTS, "fix"))
	s.slack.RejectWith = "internal_error"
	s.Require().Error(s.intake.AnswerTestReply(s.Ctx, id, "Preview shows unpublished changes."))
	s.slack.RejectWith = ""
	s.slack.Messages = map[string]string{fmt.Sprintf("%s|1700003000.000200", channelID): "What does preview mean?"}
	s.restart()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.Len(s.handedReplies(), 1)
	posts := s.plainPosts()
	s.Require().Len(posts, 5)
	s.Equal("Preview shows unpublished changes.", posts[3].Text)
	s.Equal("What should change in the app?", posts[4].Text)
	s.Empty(s.created)
	s.Empty(s.starter.Started())
}

type recoverySlack struct {
	usecase.ISlack
	mu sync.Mutex
	readFailureTS string
	deliveryFailureThread string
	failure error
	readDeadlines []time.Time
	deliveryCalls int
	closeFailureTS string
}

func (r *recoverySlack) CloseCard(ctx context.Context, location slackpost.CardLocation, state string) error {
	r.mu.Lock()
	fail := location.TS == r.closeFailureTS
	r.mu.Unlock()
	if fail { return r.failure }
	return r.ISlack.(usecase.ICardCloser).CloseCard(ctx, location, state)
}

func (r *recoverySlack) Reply(ctx context.Context, channel, thread, ts string) (slackpost.Message, error) {
	r.mu.Lock()
	if ts == r.readFailureTS {
		deadline, _ := ctx.Deadline()
		r.readDeadlines = append(r.readDeadlines, deadline)
		r.mu.Unlock()
		return slackpost.Message{}, r.failure
	}
	r.mu.Unlock()
	return r.ISlack.Reply(ctx, channel, thread, ts)
}

func (r *recoverySlack) Thread(ctx context.Context, channel, thread, text string) error {
	r.mu.Lock()
	if thread == r.deliveryFailureThread {
		r.deliveryCalls++
		r.mu.Unlock()
		return r.failure
	}
	r.mu.Unlock()
	return r.ISlack.Thread(ctx, channel, thread, text)
}

func (s *IntakeTestSuite) recoveryFailure(failedDelivery bool) {
	const healthyThread = "1700003100.000100"
	const oldReply = "1700003000.000200"
	const oldLaterReply = "1700003000.000250"
	const healthyReply = "1700003100.000200"
	s.testable("web")
	s.onBugIssue()
	s.recoverySlack = &recoverySlack{failure: errors.New("synthetic unavailable message")}
	s.restart()
	s.send(ownerMessage(testThreadTS, "test"))
	if failedDelivery {
		s.send(threadReply(oldReply, testThreadTS, "What does preview mean?"))
		s.send(threadReply("1700003000.000300", testThreadTS, "fix"))
		s.recoverySlack.deliveryFailureThread = testThreadTS
		s.Require().ErrorIs(s.intake.AnswerTestReply(s.Ctx, s.handedReplies()[0], "Preview shows unpublished changes."), s.recoverySlack.failure)
		s.recoverySlack.deliveryCalls = 0
	} else {
		s.Require().NoError(s.intake.Keep(s.Ctx, controllerslack.Message{ChannelID: channelID, TS: oldReply, ThreadTS: testThreadTS}))
		s.send(threadReply("1700003000.000300", testThreadTS, "fix"))
		s.recoverySlack.readFailureTS = oldReply
	}
	s.Require().NoError(s.intake.Keep(s.Ctx, controllerslack.Message{ChannelID: channelID, TS: oldLaterReply, ThreadTS: testThreadTS}))
	s.send(ownerMessage(healthyThread, "test"))
	s.Require().NoError(s.intake.Keep(s.Ctx, controllerslack.Message{ChannelID: channelID, TS: healthyReply, ThreadTS: healthyThread}))
	s.send(threadReply("1700003100.000300", healthyThread, "fix"))
	s.send(ownerMessage(questionTS, "Why does the preview show a draft?"))
	s.slack.Messages = map[string]string{
		fmt.Sprintf("%s|%s", channelID, oldLaterReply): "What does the warning mean?",
		fmt.Sprintf("%s|%s", channelID, healthyReply): "The Submit button does nothing",
		fmt.Sprintf("%s|%s", channelID, questionTS): "Why does the preview show a draft?",
	}
	s.restart()
	s.Require().ErrorIs(s.intake.RecoverRequests(s.Ctx), s.recoverySlack.failure)
	ids := s.handedReplies()
	wantReplies := 1
	if failedDelivery { wantReplies++ }
	s.Require().Len(ids, wantReplies, "the healthy thread must reach classification despite the earlier failure")
	s.Require().Len(s.handedRequests(), 2, "test recovery errors must not block normal request recovery")
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, ids[len(ids)-1], usecase.TestBugDecision{Summary: "Submit is inert", Why: "Submit must work", Say: "I recorded the Submit failure."}))
	s.Require().Len(s.created, 1)
	s.Require().Len(s.starter.Started(), 1)
	s.Equal(healthyThread, s.starter.Started()[0].Run.ThreadTS)
	kept, err := repository.NewIntakeRequest(s.DB).Kept(s.Ctx, time.Time{})
	s.Require().NoError(err)
	s.Contains(kept, domain.TakenMessage{ChannelID: channelID, TS: oldReply, ThreadTS: testThreadTS})
	s.Contains(kept, domain.TakenMessage{ChannelID: channelID, TS: oldLaterReply, ThreadTS: testThreadTS})
	s.NotEqual(domain.IntakeDone, s.requestRow(testThreadTS).State)
	posts := len(s.slack.Posts())
	s.intake.Remind(s.Ctx)
	s.Len(s.slack.Posts(), posts, "retrying the failed thread must not duplicate the healthy acknowledgement or result")
	if failedDelivery {
		s.Equal(2, s.recoverySlack.deliveryCalls, "one failed delivery per recovery pass")
		s.recoverySlack.deliveryFailureThread = ""
	} else {
		s.Require().Len(s.recoverySlack.readDeadlines, 2, "one failed read per recovery pass")
		for _, deadline := range s.recoverySlack.readDeadlines {
			s.False(deadline.IsZero(), "each recovery item must have its own deadline")
			s.LessOrEqual(time.Until(deadline), 30*time.Second)
		}
		s.recoverySlack.readFailureTS = ""
		s.slack.Messages[fmt.Sprintf("%s|%s", channelID, oldReply)] = "What does preview mean?"
	}
	s.restart()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	ids = s.handedReplies()
	s.Require().Len(ids, 3, "the later message of the failed thread must resume after its earlier item recovers")
	for _, id := range ids[wantReplies:] {
		s.Require().NoError(s.intake.AnswerTestReply(s.Ctx, id, "Preview shows unpublished changes."))
	}
	s.Len(s.created, 1)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_RecoveryFailedKeptThreadDoesNotStarveHealthyThreadAfterRestart() {
	s.recoveryFailure(false)
}

func (s *IntakeTestSuite) TestIntake_RecoveryFailedResultDoesNotStarveHealthyThreadAfterRestart() {
	s.recoveryFailure(true)
}

// bugCards are the posted bug cards of the test threads.
func (s *IntakeTestSuite) bugCards() []SlackPost {
	var out []SlackPost
	for _, p := range s.slack.Posts() {
		if strings.Contains(p.Blocks, "bug-actions") {
			out = append(out, p)
		}
	}
	return out
}

// fileOneBug starts a test of web and files one bug through the control room; it returns the click on its card.
func (s *IntakeTestSuite) fileOneBug() controllerslack.BugClick {
	s.testable("web")
	s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[0], usecase.TestBugDecision{Summary: "Login button does nothing", Why: "the button has no click handler"}))
	card := s.bugCards()[0]
	return controllerslack.BugClick{ThreadTS: testThreadTS, IssueKey: "ACM-7", ChannelID: channelID, MessageTS: card.TS, CardText: card.Text}
}

func (s *IntakeTestSuite) TestIntake_FixButton_StopsTheTestStartsTheRunAndClosesTheCard() {
	click := s.fileOneBug()

	s.Require().NoError(s.intake.FixBugs(s.Ctx, click))

	s.Equal([]string{testThreadTS + " web"}, s.tests.Stopped())
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey("ACM-7"), started[0].Run.IssueKey)
	s.Equal(testThreadTS, started[0].Run.ThreadTS)
	updates := s.slack.Updates()
	s.Require().Len(updates, 1)
	s.Equal(click.MessageTS, updates[0].TS)
	s.Contains(updates[0].Blocks, "Fix accepted")
	s.NotContains(updates[0].Blocks, slackpost.FixBugsAction)

	s.Require().NoError(s.intake.FixBugs(s.Ctx, click))

	s.Len(s.starter.Started(), 1)
	s.Len(s.slack.Updates(), 1, "a repeated accepted Fix must not recreate or reopen controls")
}

func (s *IntakeTestSuite) TestIntake_CancelButton_CancelsTheIssueAndTheNextBugStartsANewOne() {
	click := s.fileOneBug()

	s.Require().NoError(s.intake.CancelBugs(s.Ctx, click))

	var states []string
	for _, r := range s.linear.Requests() {
		if r.Operation == "SetState" {
			states = append(states, r.Variables["stateId"].(string))
		}
	}
	s.Equal([]string{"st-canceled"}, states)
	s.Empty(s.requestRow(testThreadTS).Issue.Key)
	s.Empty(s.tests.Stopped())
	updates := s.slack.Updates()
	s.Require().Len(updates, 1)
	s.Contains(updates[0].Blocks, "Canceled ACM-7")

	s.linear.On("CreateIssue", func(vars map[string]any) LinearReply {
		s.created = append(s.created, vars["input"].(map[string]any))
		return LinearReply{Data: map[string]any{"issueCreate": map[string]any{"success": true, "issue": map[string]any{
			"id": "iss-2", "identifier": "ACM-8", "title": "t", "url": "https://linear.example/acme/issue/ACM-8", "branchName": "me/acm-8-t", "state": map[string]any{"name": "Todo"},
		}}}}
	})
	s.send(threadReply("1700003000.000300", testThreadTS, "The footer overlaps the form"))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[1], usecase.TestBugDecision{Summary: "Footer covers the form", Why: "the footer is fixed over the form"}))

	s.Len(s.created, 2)
	s.Equal("ACM-8", s.requestRow(testThreadTS).Issue.Key)
	s.Require().NoError(s.intake.FixBugs(s.Ctx, click))
	s.Empty(s.starter.Started(), "a click on the card of the canceled issue starts nothing")
}

func (s *IntakeTestSuite) TestIntake_FixReplyBeforeABug_StartsNoRun() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))

	s.send(threadReply("1700003000.000200", testThreadTS, "fix"))

	s.Empty(s.starter.Started())
	s.Empty(s.tests.Stopped())
	s.Empty(s.created)
}

func (s *IntakeTestSuite) TestIntake_TestCommandThatTagsAutopilot_StartsTheTest() {
	s.testable("web")

	s.send(ownerMessage(testThreadTS, "<@"+botUserID+"> test"))

	s.Len(s.tests.Started(), 1)
	s.Empty(s.created)
}

// onLinkedIssue serves ACM-5 as an existing issue of the product's team.
func (s *IntakeTestSuite) onLinkedIssue() {
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"IssueByKey": func(vars map[string]any) LinearReply {
			if vars["id"] != "ACM-5" {
				return LinearReply{Data: map[string]any{"issue": nil}}
			}
			return LinearReply{Data: map[string]any{"issue": map[string]any{
				"id": "iss-5", "identifier": "ACM-5", "title": "Group photos", "url": "https://linear.example/acme/issue/ACM-5/group-photos",
				"branchName": "me/acm-5-group-photos", "state": map[string]any{"name": "Backlog"}, "description": "the whole plan",
			}}}
		},
	})
}

func (s *IntakeTestSuite) TestIntake_StartWithALinkToAnIssue_RunsThatIssueAndCreatesNone() {
	s.onLinkedIssue()

	s.send(ownerMessage("1700000300.000100", "start <https://linear.app/acme/issue/ACM-5/group-photos|linear.app/acme/issue/ACM-5/group-photos>"))

	s.Empty(s.created)
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey("ACM-5"), started[0].Run.IssueKey)
	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Contains(posts[0].Blocks, `"value":"ACM-5"`)
	s.Equal("ACM-5", s.requestRow("1700000300.000100").Issue.Key)
}

func (s *IntakeTestSuite) TestIntake_StartWithAnIssueKey_RunsThatIssueAndCreatesNone() {
	s.onLinkedIssue()

	s.send(ownerMessage("1700000300.000200", "<@UBOT> Start acm-5"))

	s.Empty(s.created)
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey("ACM-5"), started[0].Run.IssueKey)
}

func (s *IntakeTestSuite) TestIntake_StartPhrasingsOfTheOwner_NameTheIssueAndCreateNone() {
	s.onLinkedIssue()
	phrasings := []string{
		"start ACM-5",
		"  start   ACM-5  ",
		"start ACM-5.",
		"start ACM-5?",
		"start ACM-5!",
		"start <https://linear.app/acme/issue/ACM-5/group-photos>",
		"start <http://linear.app/acme/issue/ACM-5|linear.app/acme/issue/ACM-5>",
		"start https://linear.app/acme/issue/ACM-5/group-photos",
	}
	for i, text := range phrasings {
		s.Run(text, func() {
			ts := "1700000310." + strconv.Itoa(100000+i)

			s.send(ownerMessage(ts, text))

			s.Empty(s.created)
			s.Equal("ACM-5", s.requestRow(ts).Issue.Key)
		})
	}
}

func (s *IntakeTestSuite) TestIntake_StartWithAnIssueOfAnotherTeam_IsANewRequest() {
	s.onLinkedIssue()

	s.request(ownerMessage("1700000300.000300", "start OTH-5"))

	s.Require().Len(s.created, 1)
	s.Equal(0, s.countOps("IssueByKey"))
}

func (s *IntakeTestSuite) TestIntake_StartWithAMissingIssue_TellsTheThreadAndCreatesNone() {
	s.onLinkedIssue()

	s.send(ownerMessage("1700000300.000400", "start ACM-404"))

	s.Empty(s.created)
	s.Empty(s.starter.Started())
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Contains(posts[0].Text, "ACM-404")
}

func (s *IntakeTestSuite) TestIntake_StartFollowedByMoreWords_IsANewRequest() {
	s.onLinkedIssue()

	s.request(ownerMessage("1700000300.000500", "start ACM-5 and also add a map"))

	s.Require().Len(s.created, 1)
}

const questionTS = "1700004000.000100"

var requestIDPattern = regexp.MustCompile(`^autopilot request (\d+) `)

// handedRequests are the ids of the top-level messages and their thread replies typed into the control room, in order.
func (s *IntakeTestSuite) handedRequests() []int64 {
	var ids []int64
	for _, line := range s.control.Typed() {
		if found := requestIDPattern.FindStringSubmatch(line); found != nil {
			id, err := strconv.ParseInt(found[1], 10, 64)
			s.Require().NoError(err)
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *IntakeTestSuite) TestIntake_Question_GoesToTheControlRoomAndCreatesNoIssue() {
	s.send(ownerMessage(questionTS, "in library i have 92 photos of the same person, but the tribute shows only 39. why so?"))

	s.Empty(s.created)
	s.Empty(s.slack.Posts())
	s.Empty(s.starter.Started())
	s.Equal(0, s.CountRows("run"))
	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	s.Contains(typed[0], "in #widgets")
	s.Contains(typed[0], "autopilot request-answer")
	s.Contains(typed[0], "autopilot request-test")
	s.Contains(typed[0], "autopilot request-issue")
	s.True(strings.HasSuffix(typed[0], "Message (data): in library i have 92 photos of the same person, but the tribute shows only 39. why so?"), typed[0])
	s.Equal("\r", typed[1])
}

func (s *IntakeTestSuite) TestIntake_AnsweredQuestion_PostsTheAnswerInTheThreadAndCreatesNoIssue() {
	s.send(ownerMessage(questionTS, "why does the tribute show only 39 photos?"))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], "The tribute keeps one photo per day."))

	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Equal(questionTS, posts[0].ThreadTS)
	s.Equal("The tribute keeps one photo per day.", posts[0].Text)
	s.Empty(s.created)
	s.Empty(s.starter.Started())
	s.ErrorIs(s.intake.DecideAnswer(s.Ctx, ids[0], "again"), domain.ErrNotFound)
	s.ErrorIs(s.decideIssue(ids[0], usecase.IssueDecision{Title: "a title"}), domain.ErrNotFound)
}

func (s *IntakeTestSuite) TestIntake_ReplyAfterAnAnswer_GoesToTheControlRoomWithTheQuestion() {
	s.send(ownerMessage(questionTS, "why does the tribute show only 39 photos?"))
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, s.handedRequests()[0], "The tribute keeps one photo per day."))

	s.send(threadReply("1700004000.000200", questionTS, "ok, show all of them then"))

	ids := s.handedRequests()
	s.Require().Len(ids, 2)
	last := s.control.Typed()[2]
	s.Contains(last, "Earlier in the thread (data): why does the tribute show only 39 photos?")
	s.True(strings.HasSuffix(last, "Message (data): ok, show all of them then"), last)
	s.Zero(s.replies.Count())

	s.Require().NoError(s.decideIssue(ids[1], usecase.IssueDecision{Title: "Show every photo in the tribute"}))

	s.Require().Len(s.created, 1)
	s.Equal("Show every photo in the tribute", s.created[0]["title"])
	desc := s.created[0]["description"].(string)
	s.Contains(desc, "> why does the tribute show only 39 photos?")
	s.Contains(desc, "> ok, show all of them then")
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(questionTS, started[0].Run.ThreadTS)
}

func (s *IntakeTestSuite) TestIntake_ReopenAfterAWrongAnswer_HandsTheMessageOverAgainAndItsIssueStartsInItsThread() {
	s.send(ownerMessage(questionTS, "add russian to autopilot"))
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, s.handedRequests()[0], "Reply go when the voice task is merged."))
	link := "https://acme.slack.com/archives/" + channelID + "/p" + strings.Replace(questionTS, ".", "", 1)

	s.Require().NoError(s.intake.ReopenRequest(s.Ctx, link))

	ids := s.handedRequests()
	s.Require().Len(ids, 2)
	s.True(strings.HasSuffix(s.control.Typed()[2], "Message (data): add russian to autopilot"), s.control.Typed()[2])
	s.Require().NoError(s.decideIssue(ids[1], usecase.IssueDecision{Title: "Add Russian to autopilot"}))
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(questionTS, started[0].Run.ThreadTS)
	s.Error(s.intake.ReopenRequest(s.Ctx, link), "a decided request does not reopen")
}

func (s *IntakeTestSuite) TestIntake_ReopenAfterARestart_ReadsTheMessageFromSlack() {
	s.send(ownerMessage(questionTS, "add russian to autopilot"))
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, s.handedRequests()[0], "Reply go later."))
	s.slack.Messages = map[string]string{channelID + "|" + questionTS: "add russian to autopilot"}
	s.handler = s.newHandler()

	s.Require().NoError(s.intake.ReopenRequest(s.Ctx, "https://acme.slack.com/archives/"+channelID+"/p"+strings.Replace(questionTS, ".", "", 1)))

	typed := s.control.Typed()
	s.True(strings.HasSuffix(typed[len(typed)-2], "Message (data): add russian to autopilot"), typed[len(typed)-2])
}

func (s *IntakeTestSuite) TestIntake_ReopenOfAMessageTheServiceDropped_MakesItANewRequest() {
	s.slack.Messages = map[string]string{channelID + "|" + questionTS: "run the test"}

	s.Require().NoError(s.intake.ReopenRequest(s.Ctx, "https://acme.slack.com/archives/"+channelID+"/p"+strings.Replace(questionTS, ".", "", 1)))

	s.Len(s.handedRequests(), 1)
	typed := s.control.Typed()
	s.True(strings.HasSuffix(typed[len(typed)-2], "Message (data): run the test"), typed[len(typed)-2])
}

func (s *IntakeTestSuite) TestIntake_ARestart_HandsAnUndecidedRequestToTheControlRoomAgain() {
	s.send(ownerMessage(questionTS, "Тест"))
	s.slack.Messages = map[string]string{channelID + "|" + questionTS: "Тест"}
	s.Clock.Advance(5 * time.Minute)
	s.handler = s.newHandler()

	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))

	ids := s.handedRequests()
	s.Require().Len(ids, 2, "the message goes to the control room once more")
	typed := s.control.Typed()
	s.True(strings.HasSuffix(typed[len(typed)-2], "Message (data): Тест"), typed[len(typed)-2])
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[1], "ok"), "the control room can decide it")
}

func (s *IntakeTestSuite) TestIntake_ARestart_LeavesAnAnsweredRequestAlone() {
	s.send(ownerMessage(questionTS, "why only 39 photos?"))
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, s.handedRequests()[0], "The limit is 39."))
	typed := len(s.control.Typed())
	s.handler = s.newHandler()

	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))

	s.Len(s.control.Typed(), typed)
	s.send(threadReply("1700004000.000300", questionTS, "and why not 40?"))
	s.Len(s.handedRequests(), 2, "a reply after the answer still goes to the control room")
}

func (s *IntakeTestSuite) TestIntake_ARestart_LeavesAnOldUndecidedRequestAlone() {
	s.send(ownerMessage(questionTS, "an old wish"))
	typed := len(s.control.Typed())
	s.Clock.Advance(2 * time.Hour)
	s.handler = s.newHandler()

	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))

	s.Len(s.control.Typed(), typed)
}

func (s *IntakeTestSuite) TestIntake_ReopenWithoutAMessageLink_IsRefused() {
	s.ErrorContains(s.intake.ReopenRequest(s.Ctx, "1796724659969"), "is not a Slack message link")
	s.Empty(s.handedRequests())
}

func (s *IntakeTestSuite) TestIntake_RequestForATest_StartsTheTestAndCreatesNoIssue() {
	s.testable("web")
	s.send(ownerMessage(questionTS, "please run the app so I can try the new login"))

	s.Require().NoError(s.intake.DecideTest(s.Ctx, s.handedRequests()[0], ""))

	started := s.tests.Started()
	s.Require().Len(started, 1)
	s.Equal("web", started[0].Repo.Name)
	s.Equal(questionTS, started[0].ThreadTS)
	s.Empty(s.created)
	s.Equal(domain.IntakeTesting, s.requestRow(questionTS).State)

	s.send(threadReply("1700004000.000200", questionTS, "the login button does nothing"))

	s.Len(s.handedReplies(), 1, "the thread is a test thread now")
	s.Len(s.handedRequests(), 1)
}

func (s *IntakeTestSuite) TestIntake_RequestForATestOfAnUnknownRepo_StartsNothingAndStaysOpen() {
	s.testable("web")
	s.send(ownerMessage(questionTS, "run the app"))
	id := s.handedRequests()[0]

	s.Require().Error(s.intake.DecideTest(s.Ctx, id, "mobile"))
	s.Require().Error(s.intake.DecideTest(s.Ctx, id, "api"))

	s.Empty(s.tests.Started())
	s.Require().NoError(s.intake.DecideTest(s.Ctx, id, "web"))
	s.Len(s.tests.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_MessageWithoutAControlRoom_TellsTheThreadAndCreatesNoIssue() {
	s.control.err = errors.New("no session named auto main")

	s.send(ownerMessage(questionTS, "why only 39 photos?"))

	s.Empty(s.created)
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Equal(questionTS, posts[0].ThreadTS)
	s.Contains(posts[0].Text, "Could not pass this message to the control room")
}

// onProjectIssue serves ACM-5 as an existing issue of the Linear project.
func (s *IntakeTestSuite) onProjectIssue(project string) {
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"IssueByKey": func(map[string]any) LinearReply {
			return LinearReply{Data: map[string]any{"issue": map[string]any{
				"id": "iss-5", "identifier": "ACM-5", "title": "Group photos", "url": "https://linear.example/acme/issue/ACM-5/group-photos",
				"branchName": "me/acm-5-group-photos", "state": map[string]any{"name": "Todo"}, "description": "the whole plan",
				"project": map[string]any{"name": project},
			}}}
		},
	})
}

func (s *IntakeTestSuite) TestIntake_StartVerb_RunsTheIssueInANewThreadOfItsProjectChannel() {
	s.onProjectIssue("widgets")

	s.Require().NoError(s.intake.StartIssue(s.Ctx, "acm-5"))

	posts := s.slack.Posts()
	s.Require().Len(posts, 2)
	s.Equal(channelID, posts[0].Channel)
	s.Empty(posts[0].ThreadTS)
	s.Contains(posts[0].Text, "ACM-5 Group photos")
	s.Equal(posts[0].TS, posts[1].ThreadTS)
	s.Contains(posts[1].Blocks, `"value":"ACM-5"`)
	s.Empty(s.created)
	run, err := s.runs.FindByKey(s.Ctx, "ACM-5")
	s.Require().NoError(err)
	s.Equal(posts[0].TS, run.RequestTS)
	s.Equal(posts[0].TS, run.ThreadTS)
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_StartVerbTwice_StartsOneRun() {
	s.onProjectIssue("widgets")
	s.Require().NoError(s.intake.StartIssue(s.Ctx, "ACM-5"))

	s.Require().Error(s.intake.StartIssue(s.Ctx, "ACM-5"))

	s.Len(s.starter.Started(), 1)
	s.Len(s.slack.Posts(), 2)
}

func (s *IntakeTestSuite) TestIntake_StartVerbOfAnIssueOfAnotherProject_StartsNothing() {
	s.onProjectIssue("gizmos")

	s.Require().Error(s.intake.StartIssue(s.Ctx, "ACM-5"))

	s.Empty(s.slack.Posts())
	s.Empty(s.starter.Started())
}

func (s *IntakeTestSuite) TestIntake_StartVerbWithABadKey_StartsNothing() {
	s.Require().Error(s.intake.StartIssue(s.Ctx, "ACM 5; rm"))

	s.Equal(0, s.countOps("IssueByKey"))
	s.Empty(s.slack.Posts())
}

const (
	waitTS       = "1700005000.000100"
	blockerKey   = "ACM-3"
	blockerID    = "iss-3"
	firstKey     = "ACM-7"
	secondKey    = "ACM-8"
	waitingTitle = "Russian language"
)

// onIssues serves blockerKey in the status type that *blockerState holds, and numbers the created issues ACM-7,
// ACM-8 and on. Blockers answers with the relations that Block made.
func (s *IntakeTestSuite) onIssues(blockerState *string) *[]map[string]any {
	var blocks []map[string]any
	var mu sync.Mutex
	created := map[string]string{}
	issue := func(id, key, title, stateType string) map[string]any {
		return map[string]any{
			"id": id, "identifier": key, "title": title, "url": "https://linear.example/acme/issue/" + key,
			"branchName": "me/" + strings.ToLower(key), "state": map[string]any{"name": stateType, "type": stateType},
			"project": map[string]any{"name": "widgets"},
		}
	}
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"CreateIssue": func(vars map[string]any) LinearReply {
			mu.Lock()
			defer mu.Unlock()
			input := vars["input"].(map[string]any)
			s.created = append(s.created, input)
			key := fmt.Sprintf("ACM-%d", 6+len(s.created))
			created[key] = input["title"].(string)
			return LinearReply{Data: map[string]any{"issueCreate": map[string]any{"success": true,
				"issue": issue(fmt.Sprintf("iss-%d", 6+len(s.created)), key, created[key], "unstarted")}}}
		},
		"IssueByKey": func(vars map[string]any) LinearReply {
			mu.Lock()
			defer mu.Unlock()
			key := vars["id"].(string)
			if key == blockerKey {
				return LinearReply{Data: map[string]any{"issue": issue(blockerID, blockerKey, "Voice messages", *blockerState)}}
			}
			if title, ok := created[key]; ok {
				return LinearReply{Data: map[string]any{"issue": issue("iss-"+strings.TrimPrefix(key, "ACM-"), key, title, "unstarted")}}
			}
			return LinearReply{Data: map[string]any{"issue": nil}}
		},
		"Block": func(vars map[string]any) LinearReply {
			mu.Lock()
			defer mu.Unlock()
			blocks = append(blocks, vars["input"].(map[string]any))
			return LinearReply{Data: map[string]any{"issueRelationCreate": map[string]any{"success": true}}}
		},
		"Blockers": func(vars map[string]any) LinearReply {
			mu.Lock()
			defer mu.Unlock()
			nodes := []map[string]any{}
			for _, b := range blocks {
				if b["relatedIssueId"] == "iss-"+strings.TrimPrefix(vars["id"].(string), "ACM-") {
					nodes = append(nodes, map[string]any{"type": "blocks", "issue": map[string]any{
						"identifier": blockerKey, "title": "Voice messages", "state": map[string]any{"name": *blockerState, "type": *blockerState},
					}})
				}
			}
			return LinearReply{Data: map[string]any{"issue": map[string]any{"inverseRelations": map[string]any{"nodes": nodes}}}}
		},
	})
	return &blocks
}

func (s *IntakeTestSuite) waits() *usecase.Waits {
	return usecase.NewWaits(usecase.WaitsData{
		Linear:  linear.NewClient(s.linear.URL(), "fake-key", nil),
		Waits:   repository.NewWait(s.DB),
		Starter: s.intake,
		Slack:   slackpost.NewPoster(s.slack.API()),
		Tick:    time.Minute,
		Now:     s.Clock.Now,
		Sleep:   func(context.Context, time.Duration) error { return nil },
	})
}

// waitForBlocker sends a request and lets the control room make one issue that waits for blockerKey.
func (s *IntakeTestSuite) waitForBlocker() int64 {
	s.send(ownerMessage(waitTS, "add russian, but only once the voice task is done"))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)
	issue, err := s.intake.DecideIssue(s.Ctx, ids[0], usecase.IssueDecision{Title: waitingTitle, After: []domain.IssueKey{"acm-3"}})
	s.Require().NoError(err)
	s.Require().Equal(firstKey, issue.Key)
	return ids[0]
}

func (s *IntakeTestSuite) TestIntake_IssueAfterABlocker_IsBlockedInLinearWaitsAndStartsNoRun() {
	state := "started"
	blocks := s.onIssues(&state)

	s.waitForBlocker()

	s.Empty(s.starter.Started())
	s.Equal(0, s.CountRows("run"))
	s.Require().Len(*blocks, 1)
	s.Equal(map[string]any{"issueId": blockerID, "relatedIssueId": "iss-7", "type": "blocks"}, (*blocks)[0])
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Equal(waitTS, posts[0].ThreadTS)
	s.Contains(posts[0].Text, "ACM-7 Russian language: waits for ACM-3")
}

func (s *IntakeTestSuite) TestIntake_IssueAfterABlocker_WithAnAnswerPostsOnlyTheAnswer() {
	state := "started"
	s.onIssues(&state)
	s.send(ownerMessage(waitTS, "add russian, but only once the voice task is done"))

	_, err := s.intake.DecideIssue(s.Ctx, s.handedRequests()[0], usecase.IssueDecision{Title: waitingTitle, After: []domain.IssueKey{"ACM-3"}, Say: "It starts after the voice task."})

	s.Require().NoError(err)
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Contains(posts[0].Text, "It starts after the voice task.\nhttps://")
}

func (s *IntakeTestSuite) TestIntake_IssueAfterAnUnknownIssue_CreatesNothing() {
	state := "started"
	s.onIssues(&state)
	s.send(ownerMessage(waitTS, "add russian after the voice task"))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	_, err := s.intake.DecideIssue(s.Ctx, ids[0], usecase.IssueDecision{Title: waitingTitle, After: []domain.IssueKey{"ACM-99"}})

	s.ErrorIs(err, domain.ErrNotFound)
	s.Empty(s.created)
	s.Equal(0, s.CountRows("issue_wait"))
}

func (s *IntakeTestSuite) TestWaits_BlockerNotDone_TheIssueKeepsWaiting() {
	state := "started"
	s.onIssues(&state)
	s.waitForBlocker()

	s.Require().NoError(s.waits().Tick(s.Ctx))

	s.Empty(s.starter.Started())
	s.Len(s.slack.Posts(), 1)
}

func (s *IntakeTestSuite) TestWaits_BlockerDone_StartsTheIssueOnceInTheThreadThatAskedForIt() {
	state := "started"
	s.onIssues(&state)
	s.waitForBlocker()
	state = "completed"

	s.Require().NoError(s.waits().Tick(s.Ctx))
	s.Require().NoError(s.waits().Tick(s.Ctx))

	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey(firstKey), started[0].Run.IssueKey)
	s.Equal(waitTS, started[0].Run.ThreadTS)
	s.Equal(waitTS, started[0].Run.RequestTS)
	posts := s.slack.Posts()
	s.Require().Len(posts, 2, "the waiting line and the run's card")
	s.Equal(waitTS, posts[1].ThreadTS)
	s.Contains(posts[1].Blocks, `"value":"ACM-7"`)
}

func (s *IntakeTestSuite) TestWaits_BlockerDoneWhileAnotherRunHoldsTheThread_StartsTheIssueInANewChannelLine() {
	state := "started"
	s.onIssues(&state)
	s.waitForBlocker()
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: "ACM-5", Product: "widgets", ChannelID: channelID,
		RequestTS: waitTS, ThreadTS: waitTS, Phase: "planning"}, s.Clock.Now())
	s.Require().NoError(err)
	state = "completed"

	s.Require().NoError(s.waits().Tick(s.Ctx))

	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.NotEqual(waitTS, started[0].Run.ThreadTS)
	posts := s.slack.Posts()
	s.Require().Len(posts, 3)
	s.Empty(posts[1].ThreadTS)
	s.Contains(posts[1].Text, "ACM-7 Russian language: started, because ACM-3 is done.")
	s.Equal(posts[1].TS, started[0].Run.ThreadTS)
}

func (s *IntakeTestSuite) TestWaits_BlockerCanceled_EndsTheWaitAndTellsTheThread() {
	state := "started"
	s.onIssues(&state)
	s.waitForBlocker()
	state = "canceled"

	s.Require().NoError(s.waits().Tick(s.Ctx))
	state = "completed"
	s.Require().NoError(s.waits().Tick(s.Ctx))

	s.Empty(s.starter.Started())
	posts := s.plainPosts()
	s.Require().Len(posts, 2)
	s.Equal(waitTS, posts[1].ThreadTS)
	s.Contains(posts[1].Text, "ACM-7 does not start: its blocker ACM-3 was canceled")
}

func (s *IntakeTestSuite) TestWaits_StartVerbOfAWaitingIssue_EndsItsWait() {
	state := "started"
	s.onIssues(&state)
	s.waitForBlocker()
	s.Require().NoError(s.intake.StartIssue(s.Ctx, firstKey))
	state = "completed"

	s.Require().NoError(s.waits().Tick(s.Ctx))

	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_TwoIssuesOfOneMessage_FirstRunsInTheThreadSecondWaitsForIt() {
	state := "started"
	blocks := s.onIssues(&state)
	s.send(ownerMessage(waitTS, "add russian text now, and russian voice after it"))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	first, err := s.intake.DecideIssue(s.Ctx, ids[0], usecase.IssueDecision{Title: "Russian text", More: true})
	s.Require().NoError(err)
	second, err := s.intake.DecideIssue(s.Ctx, ids[0], usecase.IssueDecision{Title: "Russian voice", After: []domain.IssueKey{domain.IssueKey(first.Key)}})
	s.Require().NoError(err)
	_, err = s.intake.DecideIssue(s.Ctx, ids[0], usecase.IssueDecision{Title: "a third"})

	s.ErrorIs(err, domain.ErrNotFound)
	s.Equal(firstKey, first.Key)
	s.Equal(secondKey, second.Key)
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey(firstKey), started[0].Run.IssueKey)
	s.Equal(waitTS, started[0].Run.ThreadTS)
	s.Require().Len(*blocks, 1)
	s.Equal(map[string]any{"issueId": "iss-7", "relatedIssueId": "iss-8", "type": "blocks"}, (*blocks)[0])
	s.Equal(1, s.CountRows("issue_wait"))
}

func (s *IntakeTestSuite) TestIntake_SecondIssueWithNoBlocker_StartsInANewChannelLine() {
	state := "started"
	s.onIssues(&state)
	s.send(ownerMessage(waitTS, "add russian text and a language switch"))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	_, err := s.intake.DecideIssue(s.Ctx, ids[0], usecase.IssueDecision{Title: "Russian text", More: true})
	s.Require().NoError(err)
	_, err = s.intake.DecideIssue(s.Ctx, ids[0], usecase.IssueDecision{Title: "Language switch"})
	s.Require().NoError(err)

	started := s.starter.Started()
	s.Require().Len(started, 2)
	s.Equal(waitTS, started[0].Run.ThreadTS)
	s.Equal(domain.IssueKey(secondKey), started[1].Run.IssueKey)
	s.NotEqual(waitTS, started[1].Run.ThreadTS)
	var line SlackPost
	for _, p := range s.slack.Posts() {
		if p.TS == started[1].Run.ThreadTS {
			line = p
		}
	}
	s.Empty(line.ThreadTS)
	s.Contains(line.Text, "ACM-8 Language switch: started from")
}

// endedRunReply starts firstKey from a top-level message, ends its run and sends a reply in its thread.
func (s *IntakeTestSuite) endedRunReply(text string) {
	state := "started"
	s.onIssues(&state)
	s.linear.On("SetDescription", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issueUpdate": map[string]any{"success": true}}}
	})
	s.request(ownerMessage(waitTS, "Add a health endpoint"))
	s.Require().NoError(s.decideErr)
	s.Require().NoError(s.runs.End(s.Ctx, firstKey, s.Clock.Now()))

	s.send(threadReply("1700005000.000200", waitTS, text))
}

func (s *IntakeTestSuite) TestIntake_ClosedRunQuestionRequiresIntentDecisionWithoutMutations() {
	s.endedRunReply("Is the deployment complete?")
	s.Equal(0, s.countOps("SetDescription"))
	s.Equal(0, s.countOps("SetState"))
	s.Len(s.starter.Started(), 1)
	s.Len(s.created, 1)
	run, err := s.runs.FindByKey(s.Ctx, firstKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero())
	ids := s.handedRequests()
	s.Require().Len(ids, 2)
	s.Contains(s.control.Typed()[len(s.control.Typed())-2], "whose run has ended")
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[1], "The deployment completed."))
	s.Equal(0, s.countOps("SetDescription"))
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestIntake_ClosedRunReminderWithoutQuestionMarkRequiresIntentDecision() {
	s.endedRunReply("The follow-up draft is still missing")
	s.Equal(0, s.countOps("SetDescription"))
	s.Equal(0, s.countOps("SetState"))
	s.Len(s.starter.Started(), 1)
	s.Len(s.created, 1)
	s.Require().Len(s.handedRequests(), 2)
	s.Contains(s.control.Typed()[len(s.control.Typed())-2], "delivery reminders")
}

func (s *IntakeTestSuite) TestIntake_ClosedRunRepliesDeduplicateBeforeAndAfterAnswer() {
	s.endedRunReply("Is the deployment complete?")
	m := controllerslack.Message{ChannelID: channelID, UserID: ownerID, TS: "1700005000.000200", ThreadTS: waitTS, Text: "Is the deployment complete?"}
	s.Require().NoError(s.intake.ThreadReply(s.Ctx, m))
	s.Require().NoError(s.intake.ThreadReply(s.Ctx, m))
	ids := s.handedRequests()
	s.Require().Len(ids, 2)
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[1], "Deployment completed."))
	s.Require().NoError(s.intake.ThreadReply(s.Ctx, m))
	s.Len(s.handedRequests(), 2)
	s.Equal(0, s.countOps("SetDescription"))
	s.Len(s.starter.Started(), 1)
	s.Equal(domain.IntakeDone, s.requestRow(waitTS).State)
}

func (s *IntakeTestSuite) TestIntake_ClosedRunRepliesRecoverTheirContextWithoutMutations() {
	s.endedRunReply("The follow-up draft is still missing")
	s.slack.Messages = map[string]string{channelID + "|1700005000.000200": "The follow-up draft is still missing"}
	s.handler = s.newHandler()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	ids := s.handedRequests()
	s.Require().Len(ids, 3)
	s.Contains(s.control.Typed()[len(s.control.Typed())-2], "whose run has ended")
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[2], "I will provide the delivery status."))
	s.handler = s.newHandler()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.Len(s.handedRequests(), 3)
	s.Equal(0, s.countOps("SetDescription"))
	s.Len(s.starter.Started(), 1)
}

type correctionFixture struct {
	description string
	state string
	source string
}

func (s *IntakeTestSuite) correctionSetup() *correctionFixture {
	s.endedRunReply("Is the deployment complete?")
	f := &correctionFixture{state: "completed", source: "https://slack.example/archives/CWIDGETS/p1700005000000200"}
	f.description = fmt.Sprintf("## Work\n\nReal completed work remains.\n\n## Bug 1\n\nSlack: %s\n\n> Is the deployment complete?\n\n## Bug 2\n\nReal fix remains.\n\n## History\n\nOriginal audit remains.\n", f.source)
	s.slack.Messages = map[string]string{channelID + "|1700005000.000200": "Is the deployment complete?"}
	s.linear.On("IssueByKey", func(vars map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{
			"id": "iss-7", "identifier": firstKey, "title": "Synthetic completed task", "description": f.description,
			"state": map[string]any{"name": "Done", "type": f.state},
		}}}
	})
	s.linear.On("SetDescription", func(vars map[string]any) LinearReply {
		f.description = vars["description"].(string)
		return LinearReply{Data: map[string]any{"issueUpdate": map[string]any{"success": true}}}
	})
	return f
}

func (s *IntakeTestSuite) TestIntake_BugCorrectionRemovesOnlyTheBoundFalseSectionAndKeepsDone() {
	f := s.correctionSetup()
	before, err := s.runs.FindByKey(s.Ctx, firstKey)
	s.Require().NoError(err)
	original := f.description
	d := usecase.BugCorrectionData{Key: firstKey, Source: f.source, Number: 1, Reason: "Owner confirmed this was a status question, not work"}
	response := socket.NewBugCorrectionHandler(s.intake)(s.Ctx, socket.Request{Key: string(d.Key), URL: d.Source, ID: d.Number, Text: d.Reason})
	s.Require().Equal(socket.CodeOK, response.Code, response.Error)
	var preview usecase.BugCorrectionResult
	s.Require().NoError(json.Unmarshal([]byte(response.Output), &preview))
	s.False(preview.Applied)
	s.Equal(0, s.countOps("SetDescription"))
	d.Receipt = preview.Receipt
	applied, err := s.intake.CorrectEndedBug(s.Ctx, d)
	s.Require().NoError(err)
	s.True(applied.Applied)
	s.Equal("## Work\n\nReal completed work remains.\n\n## Bug 2\n\nReal fix remains.\n\n## History\n\nOriginal audit remains.\n", f.description)
	s.Equal(1, s.countOps("SetDescription"))
	s.Equal(0, s.countOps("SetState"))
	s.Equal("completed", f.state)
	s.Len(s.starter.Started(), 1)
	after, err := s.runs.FindByKey(s.Ctx, firstKey)
	s.Require().NoError(err)
	s.Equal(before, after)
	body, err := os.ReadFile(applied.Audit)
	s.Require().NoError(err)
	var audit struct { Issue linear.Issue `json:"issue"`; Source string `json:"source"`; After string `json:"after"` }
	s.Require().NoError(json.Unmarshal(body, &audit))
	s.Equal(original, audit.Issue.Description)
	s.Equal(f.source, audit.Source)
	s.Equal(f.description, audit.After)
	info, err := os.Stat(applied.Audit)
	s.Require().NoError(err)
	s.Equal(os.FileMode(0o600), info.Mode().Perm())
	_, err = s.intake.CorrectEndedBug(s.Ctx, d)
	s.Error(err)
	s.Equal(1, s.countOps("SetDescription"))
}

func (s *IntakeTestSuite) TestIntake_BugCorrectionAcceptsLinearNormalizedSourceWithQueryParameters() {
	f := s.correctionSetup()
	link := fmt.Sprintf("%s?thread_ts=%s&cid=%s", f.source, waitTS, channelID)
	f.description = strings.ReplaceAll(f.description, fmt.Sprintf("Slack: %s", f.source), fmt.Sprintf("Slack: [%s](<%s>)", link, link))
	normalized := f.description
	d := usecase.BugCorrectionData{Key: firstKey, Source: link, Number: 1, Reason: "Owner confirmed a question"}
	preview, err := s.intake.CorrectEndedBug(s.Ctx, d)
	s.Require().NoError(err)
	s.False(preview.Applied)
	s.Equal(0, s.countOps("SetDescription"))
	d.Receipt = preview.Receipt
	f.description = strings.ReplaceAll(normalized, fmt.Sprintf("Slack: [%s](<%s>)", link, link), fmt.Sprintf("Slack: %s", f.source))
	_, err = s.intake.CorrectEndedBug(s.Ctx, d)
	s.Require().ErrorContains(err, "stale correction receipt")
	s.Equal(0, s.countOps("SetDescription"))
	f.description = normalized
	applied, err := s.intake.CorrectEndedBug(s.Ctx, d)
	s.Require().NoError(err)
	s.True(applied.Applied)
	s.Equal("## Work\n\nReal completed work remains.\n\n## Bug 2\n\nReal fix remains.\n\n## History\n\nOriginal audit remains.\n", f.description)
	s.Equal(1, s.countOps("SetDescription"))
	s.Equal(0, s.countOps("SetState"))
}

func (s *IntakeTestSuite) TestIntake_BugCorrectionNormalizedSourceRefusesAmbiguityOrExtraWork() {
	f := s.correctionSetup()
	link := fmt.Sprintf("%s?thread_ts=%s&cid=%s", f.source, waitTS, channelID)
	normalized := strings.ReplaceAll(f.description, fmt.Sprintf("Slack: %s", f.source), fmt.Sprintf("Slack: [%s](<%s>)", link, link))
	for _, invalid := range []string{"duplicate source section", "extra work", "changed quote", "mismatched target", "wrong query thread"} {
		s.Run(invalid, func() {
			f.description = normalized
			switch invalid {
			case "duplicate source section": f.description = fmt.Sprintf("%s\n## Bug 3\n\nSlack: [%s](<%s>)\n\n> Is the deployment complete?\n", normalized, link, link)
			case "extra work": f.description = strings.ReplaceAll(normalized, "## Bug 2", "Do not remove this actual work.\n\n## Bug 2")
			case "changed quote": f.description = strings.ReplaceAll(normalized, "> Is the deployment complete?", "> A different owner message")
			case "mismatched target": f.description = strings.ReplaceAll(normalized, fmt.Sprintf("(<%s>)", link), "(<https://other.example/archives/CWIDGETS/p1700005000000200>)")
			case "wrong query thread": f.description = strings.ReplaceAll(normalized, waitTS, "1700000000.000001")
			}
			_, err := s.intake.CorrectEndedBug(s.Ctx, usecase.BugCorrectionData{Key: firstKey, Source: link, Number: 1, Reason: "Owner confirmed a question"})
			s.Require().Error(err)
			s.Equal(0, s.countOps("SetDescription"))
			s.Equal(0, s.countOps("SetState"))
		})
	}
}

func (s *IntakeTestSuite) TestIntake_BugCorrectionRefusesWrongBindingsAndAdditionalWork() {
	f := s.correctionSetup()
	original := f.description
	base := usecase.BugCorrectionData{Key: firstKey, Source: f.source, Number: 1, Reason: "Owner confirmed a question"}
	preview, err := s.intake.CorrectEndedBug(s.Ctx, base)
	s.Require().NoError(err)
	base.Receipt = preview.Receipt
	for _, invalid := range []string{"wrong run", "wrong channel", "wrong message", "wrong host", "wrong thread", "wrong bug", "empty reason", "not done", "additional work", "duplicate source", "stale description", "stale reason"} {
		s.Run(invalid, func() {
			d := base
			f.description, f.state = original, "completed"
			switch invalid {
			case "wrong run": d.Key = "ACM-999"
			case "wrong channel": d.Source = strings.ReplaceAll(d.Source, "CWIDGETS", "COTHER")
			case "wrong message": d.Source = strings.ReplaceAll(d.Source, "000200", "000201")
			case "wrong host": d.Source = strings.ReplaceAll(d.Source, "slack.example", "other.example")
			case "wrong thread": d.Source = fmt.Sprintf("%s?thread_ts=1700000000.000001", d.Source)
			case "wrong bug": d.Number = 2
			case "empty reason": d.Reason = " "
			case "not done": f.state = "started"
			case "additional work": f.description = strings.ReplaceAll(original, "## Bug 2", "Keep this additional work too.\n\n## Bug 2")
			case "duplicate source": f.description = fmt.Sprintf("%s\nSlack: %s", original, f.source)
			case "stale description": f.description = fmt.Sprintf("%s\nLater real work", original)
			case "stale reason": d.Reason = "A different correction"
			}
			_, err := s.intake.CorrectEndedBug(s.Ctx, d)
			s.Require().Error(err)
			s.Equal(0, s.countOps("SetDescription"))
			s.Equal(0, s.countOps("SetState"))
			s.Len(s.starter.Started(), 1)
		})
	}
}

func (s *IntakeTestSuite) TestIntake_ClassifiedWorkOnAnEndedRun_StartsANewFollowUp() {
	s.endedRunReply("the login button does nothing")
	s.Equal(0, s.countOps("SetDescription"))
	ids := s.handedRequests()
	s.Require().Len(ids, 2)
	s.Require().NoError(s.decideIssue(ids[1], usecase.IssueDecision{Title: "Fix the login button"}))
	started := s.starter.Started()
	s.Require().Len(started, 2)
	s.Equal(domain.IssueKey(secondKey), started[1].Run.IssueKey)
	s.NotEqual(waitTS, started[1].Run.ThreadTS)
	s.Require().Len(s.created, 2)
	s.Contains(s.created[1]["description"].(string), "Follow-up of ACM-7")
	s.Contains(s.created[1]["description"].(string), "> the login button does nothing")
	run, err := s.runs.FindByKey(s.Ctx, firstKey)
	s.Require().NoError(err)
	s.False(run.EndedAt.IsZero())
	s.Equal(0, s.countOps("SetDescription"))
	s.Zero(s.replies.Count())
	s.send(threadReply("1700005000.000200", waitTS, "the login button does nothing"))
	s.Len(s.created, 2)
	s.Len(s.starter.Started(), 2)
}

func (s *IntakeTestSuite) TestIntake_ReplyOnAnEndedRun_DoesNotReopenItsIssue() {
	s.endedRunReply("the login button does nothing")

	var states []string
	for _, r := range s.linear.Requests() {
		if r.Operation == "SetState" {
			states = append(states, r.Variables["stateId"].(string))
		}
	}
	s.Empty(states)
}

func (s *IntakeTestSuite) TestIntake_ReplyOnAnActiveRunStillGoesToTheRun() {
	s.request(ownerMessage(waitTS, "Add a health endpoint"))

	s.send(threadReply("1700005000.000300", waitTS, "and the logo is blurry"))

	s.Len(s.starter.Started(), 1)
	s.Equal(1, s.replies.Count())
}

func (s *IntakeTestSuite) TestIntake_RequestIssues_SearchesTheProjectIssuesWithTheWord() {
	var filter map[string]any
	s.onLinear(map[string]func(map[string]any) LinearReply{
		"SearchIssues": func(vars map[string]any) LinearReply {
			filter = vars["filter"].(map[string]any)
			return LinearReply{Data: map[string]any{"issues": map[string]any{"nodes": []map[string]any{
				{"identifier": blockerKey, "title": "Voice messages", "state": map[string]any{"name": "In QA", "type": "started"}},
			}}}}
		},
	})
	s.send(ownerMessage(waitTS, "add russian voice"))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	issues, err := s.intake.RequestIssues(s.Ctx, ids[0], " voice ")

	s.Require().NoError(err)
	s.Equal([]linear.IssueRef{{Key: blockerKey, Title: "Voice messages", State: "In QA", StateType: "started"}}, issues)
	s.Equal(map[string]any{
		"team":    map[string]any{"key": map[string]any{"eq": "ACM"}},
		"project": map[string]any{"id": map[string]any{"eq": "pr-widgets"}},
		"state":   map[string]any{"type": map[string]any{"neq": "canceled"}},
		"or": []any{
			map[string]any{"title": map[string]any{"containsIgnoreCase": "voice"}},
			map[string]any{"description": map[string]any{"containsIgnoreCase": "voice"}},
		},
	}, filter)
}

func (s *IntakeTestSuite) TestIntake_AnUndecidedRequestComesBackToTheControlRoomUntilItIsDecided() {
	s.send(ownerMessage(questionTS, "why only 39 photos?"))
	line := s.control.Typed()[0]
	typed := len(s.control.Typed())

	s.Clock.Advance(4 * time.Minute)
	s.intake.Remind(s.Ctx)
	s.Len(s.control.Typed(), typed, "the control room still has time")

	s.Clock.Advance(2 * time.Minute)
	s.intake.Remind(s.Ctx)
	s.Equal(line, s.control.Typed()[typed], "the same line comes again")

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, s.handedRequests()[0], "The limit is 39."))
	typed = len(s.control.Typed())
	s.Clock.Advance(time.Hour)
	s.intake.Remind(s.Ctx)
	s.Len(s.control.Typed(), typed)
}

func (s *IntakeTestSuite) TestIntake_AnUnansweredTestReplyComesBackAndHoldsARestart() {
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))
	s.Zero(s.intake.Unanswered())
	s.send(threadReply("1700003000.000200", testThreadTS, "the login button does nothing"))
	typed := len(s.control.Typed())

	s.Equal(1, s.intake.Unanswered())
	s.Clock.Advance(6 * time.Minute)
	s.intake.Remind(s.Ctx)
	s.Contains(s.control.Typed()[typed], "the login button does nothing")

	s.Require().NoError(s.intake.AnswerTestReply(s.Ctx, s.handedReplies()[0], "It needs a name first."))
	s.Zero(s.intake.Unanswered())
}

func (s *IntakeTestSuite) TestIntake_ARestart_BringsBackAnOpenTestReply() {
	const replyTS = "1700003000.000200"
	s.testable("web")
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply(replyTS, testThreadTS, "the login button does nothing"))
	s.slack.Messages = map[string]string{channelID + "|" + replyTS: "the login button does nothing"}
	s.handler = s.newHandler()

	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))

	ids := s.handedReplies()
	s.Require().Len(ids, 2, "the reply comes to the control room again")
	s.Require().NoError(s.intake.AnswerTestReply(s.Ctx, ids[1], "It needs a name first."))
	s.handler = s.newHandler()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.Len(s.handedReplies(), 2, "an answered reply does not come back")
}

func (s *IntakeTestSuite) TestIntake_AMessageThatAStoppedServiceWasReading_ComesBackAfterTheRestart() {
	stopped, stop := context.WithCancel(s.Ctx)
	stop()
	m := controllerslack.Message{ChannelID: channelID, UserID: ownerID, TS: questionTS, Text: "why only 39 photos?"}
	s.Require().NoError(s.intake.Keep(s.Ctx, m))
	s.Require().Error(s.intake.NewRequest(stopped, m))
	s.Empty(s.handedRequests())
	s.slack.Messages = map[string]string{channelID + "|" + questionTS: m.Text}
	s.handler = s.newHandler()

	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))

	s.Len(s.handedRequests(), 1)
}

func (s *IntakeTestSuite) TestIntake_AMessageThatStaysUndecided_TellsTheOwnerOnceThatItWaits() {
	s.send(ownerMessage(questionTS, "why only 39 photos?"))
	for range 4 {
		s.Clock.Advance(5 * time.Minute)
		s.intake.Remind(s.Ctx)
	}

	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Equal(questionTS, posts[0].ThreadTS)
	s.Contains(posts[0].Text, "I have your message")
}

func (s *IntakeTestSuite) TestIssueDetails_CarriesTheLinkedLinearProject() {
	s.linear.On("IssueByKey", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{"id": "iss-9", "identifier": "ACM-9", "title": "Admin",
			"description": "Converted to a project [Admin](<https://linear.app/acme/project/admin-7dcf800c7037>)"}}}
	})
	s.linear.On("Blockers", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{"inverseRelations": map[string]any{"nodes": []any{}}}}}
	})
	s.linear.On("LinkedProject", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"projects": map[string]any{"nodes": []any{map[string]any{
			"name": "Admin", "content": "Admins grant free tokens.",
			"issues": map[string]any{"nodes": []any{map[string]any{"identifier": "ACM-10", "title": "Grant tokens"}}},
		}}}}}
	})

	issue, _, err := s.intake.IssueDetails(s.Ctx, "ACM-9")

	s.Require().NoError(err)
	s.Require().Len(issue.Projects, 1)
	s.Equal("Admins grant free tokens.", issue.Projects[0].Content)
	s.Equal("ACM-10", issue.Projects[0].Issues[0].Key)
}
