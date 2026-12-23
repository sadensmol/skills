package tests

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack/slackevents"
	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/channel"
	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	controllerwhatsapp "github.com/sadensmol/autopilot/internal/controller/whatsapp"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gate/profile"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
	"github.com/sadensmol/autopilot/internal/whatsapp"
)

const (
	waPhoneID      = "PHONE1"
	waAccountID    = "WABA1"
	waOwner        = "US.13491208655302741918"
	waGroup        = "G1"
	waGroupOther   = "G2"
	waChannel      = "whatsapp:G1"
	waSlackChannel = "CWIDGETS"
	waSlackOwner   = "UOWNER"
	waAppSecret    = "app-secret-qa"      // pragma: allowlist secret
	waVerifyToken  = "verify-token-qa"    // pragma: allowlist secret
	waToken        = "wa-access-token-qa" // pragma: allowlist secret
	waVoiceMedia   = "1013859600285441"
	waIssueURL     = "https://linear.example/acme/issue/ACM-7"
)

// waDroppedIntake stands in for a service that stops right after the reply to Meta: it takes in nothing.
type waDroppedIntake struct{}

func (waDroppedIntake) NewRequest(context.Context, controllerslack.Message) error { return nil }

// waIdleTests is a device that runs no test.
type waIdleTests struct{}

func (waIdleTests) Running() (usecase.RunningTest, bool, error) {
	return usecase.RunningTest{}, false, nil
}

func (waIdleTests) Stop(context.Context, domain.IssueKey, string) (bool, error) { return false, nil }

func (waIdleTests) StopMain(context.Context, string, string, string) (bool, error) { return false, nil }

type WhatsAppTestSuite struct {
	Suite
	slack        *FakeSlack
	wa           *FakeWhatsApp
	linear       *FakeLinear
	control      *controlRoom
	starter      *runStarter
	tests        *mainTests
	runs         *repository.Run
	messages     *repository.ChannelMessage
	repoRoot     string
	filesDir     string
	widgets      config.Project
	gizmos       config.Project
	plain        config.Project
	created      []map[string]any
	voice        usecase.IVoice
	convert      []string
	template     config.EventTemplate
	whatsAppOff  bool
	dropIntake   bool
	slept        time.Duration
	router       *channel.Router
	intake       *usecase.Intake
	webhook      *controllerwhatsapp.Handler
	slackHandler *controllerslack.Handler
}

func TestWhatsAppTestSuite(t *testing.T) {
	suite.Run(t, new(WhatsAppTestSuite))
}

func (s *WhatsAppTestSuite) SetupTest() {
	s.Suite.SetupTest()
	s.slack = NewFakeSlack(s.T())
	s.wa = NewFakeWhatsApp(s.T(), waToken, waPhoneID)
	s.linear = NewFakeLinear(s.T())
	s.control = &controlRoom{}
	s.starter = &runStarter{}
	s.tests = &mainTests{}
	s.runs = repository.NewRun(s.DB)
	s.messages = repository.NewChannelMessage(s.DB)
	s.repoRoot = s.T().TempDir()
	s.filesDir = s.T().TempDir()
	s.created = nil
	s.voice = nil
	s.convert = nil
	s.template = config.EventTemplate{}
	s.whatsAppOff = false
	s.dropIntake = false
	s.slept = 0
	s.widgets = config.Project{
		SlackChannel:  "widgets",
		WhatsAppGroup: waGroup,
		LinearTeam:    "ACM",
		LinearProject: "widgets",
		Repos:         []config.Repo{{Name: "api", DefaultBranch: "main"}, {Name: "web", DefaultBranch: "main"}},
	}
	s.gizmos = config.Project{SlackChannel: "gizmos", WhatsAppGroup: waGroupOther, LinearTeam: "GIZ", Repos: []config.Repo{{Name: "gizmos-api", DefaultBranch: "main"}}}
	s.plain = config.Project{SlackChannel: "plain", LinearTeam: "PLN", Repos: []config.Repo{{Name: "plain-api", DefaultBranch: "main"}}}
	dir := s.T().TempDir()
	for _, tool := range []string{"go", "uvx", "npx", "npm", "node"} {
		s.Require().NoError(os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	}
	s.T().Setenv("PATH", dir)
	for _, repo := range []string{"api", "web"} {
		s.Require().NoError(os.MkdirAll(filepath.Join(s.repoRoot, repo, ".git"), 0o755))
		s.Require().NoError(os.WriteFile(filepath.Join(s.repoRoot, repo, "go.mod"), []byte("x"), 0o644))
	}
	s.onLinear()
	s.build()
}

func (s *WhatsAppTestSuite) registry() config.Registry {
	var r config.Registry
	r.Linear.Team = "ACM"
	r.Linear.DefaultLabel = "autopilot"
	r.Linear.Statuses = map[string]string{"todo": "Todo", "canceled": "Canceled"}
	r.Projects = []config.Project{s.widgets, s.gizmos, s.plain}
	return r
}

func (s *WhatsAppTestSuite) waClient() *whatsapp.Client {
	return whatsapp.NewClient(whatsapp.ClientData{GraphURL: whatsapp.DefaultGraphURL, PhoneNumberID: waPhoneID, Token: waToken, HTTP: s.wa.HTTP()})
}

// build wires one service process over the store: a restart is a second build.
func (s *WhatsAppTestSuite) build() {
	data := channel.RouterData{Slack: slackpost.NewPoster(s.slack.API()), Messages: s.messages, Registry: s.registry(),
		ConvertAudio: s.convert, EventTemplate: s.template, Now: s.Clock.Now}
	products := map[string]config.Project{waSlackChannel: s.widgets, "CGIZMOS": s.gizmos, "CPLAIN": s.plain}
	if !s.whatsAppOff {
		data.WhatsApp = s.waClient()
		products["whatsapp:"+waGroup] = s.widgets
		products["whatsapp:"+waGroupOther] = s.gizmos
	}
	s.router = channel.NewRouter(data)
	client := linear.NewClient(s.linear.URL(), "fake-key", nil)
	s.intake = usecase.NewIntake(usecase.IntakeData{
		Channels:        s.router,
		BotUserID:       "UBOT",
		Registry:        s.registry(),
		ChannelProducts: products,
		RepoPath:        func(repo string) string { return filepath.Join(s.repoRoot, repo) },
		Linear:          client,
		Slack:           s.router,
		Runs:            s.runs,
		Requests:        repository.NewIntakeRequest(s.DB),
		Waits:           repository.NewWait(s.DB),
		Starter:         s.starter,
		Replies:         &countedReplies{},
		Tests:           s.tests,
		TestSlots:       s.tests,
		Board: usecase.NewBoard(usecase.BoardData{Linear: client, Slack: s.router, Runs: s.runs, Waits: repository.NewWait(s.DB),
			Asks: repository.NewAsk(s.DB), Tests: waIdleTests{}, Now: s.Clock.Now}),
		Usable:          profile.Usable,
		AgtermWorkspace: "acme",
		Sessions:        s.control,
		FilesDir:        s.filesDir,
		Voice:           s.voice,
		Now:             s.Clock.Now,
	})
	var intake controllerwhatsapp.IIntake = s.intake
	if s.dropIntake {
		intake = waDroppedIntake{}
	}
	s.webhook = controllerwhatsapp.NewHandler(s.Ctx, controllerwhatsapp.HandlerData{
		AppSecret:         waAppSecret,
		VerifyToken:       waVerifyToken,
		PhoneNumberID:     waPhoneID,
		BusinessAccountID: waAccountID,
		OwnerUserID:       waOwner,
		GroupIDs:          []string{waGroup, waGroupOther},
		Messages:          s.messages,
		Taken:             repository.NewIntakeRequest(s.DB),
		Intake:            intake,
		Notices:           s.router,
		Now:               s.Clock.Now,
	})
	s.slackHandler = controllerslack.NewHandler(s.Ctx, controllerslack.HandlerData{OwnerID: waSlackOwner, ChannelIDs: []string{waSlackChannel}, Intake: s.intake})
}

func (s *WhatsAppTestSuite) onLinear() {
	s.linear.On("Viewer", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"viewer": map[string]any{"id": "u-key-owner", "name": "Key Owner", "organization": map[string]any{"urlKey": "acme"}}}}
	})
	s.linear.On("TeamByKey", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"teams": map[string]any{"nodes": []map[string]any{{"id": "team-1", "key": "ACM", "name": "Acme"}}}}}
	})
	s.linear.On("WorkflowStates", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"workflowStates": map[string]any{
			"nodes":    []map[string]any{{"id": "st-todo", "name": "Todo", "type": "unstarted"}, {"id": "st-canceled", "name": "Canceled", "type": "canceled"}},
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
			"id": "iss-1", "identifier": "ACM-7", "title": "t", "url": waIssueURL, "branchName": "me/acm-7-t", "state": map[string]any{"name": "Todo"},
		}}}}
	})
	s.linear.On("IssueByKey", func(vars map[string]any) LinearReply {
		issues := map[string]map[string]any{
			"ACM-5": {"id": "iss-5", "identifier": "ACM-5", "title": "Group photos", "url": "https://linear.example/acme/issue/ACM-5",
				"branchName": "me/acm-5", "state": map[string]any{"name": "Backlog"}, "project": map[string]any{"name": "widgets"}},
			"ACM-8": {"id": "iss-8", "identifier": "ACM-8", "title": "Tag faces", "url": "https://linear.example/acme/issue/ACM-8",
				"branchName": "me/acm-8", "state": map[string]any{"name": "In Progress"}, "project": map[string]any{"name": "widgets"}},
		}
		issue, ok := issues[fmt.Sprint(vars["id"])]
		if !ok {
			return LinearReply{Data: map[string]any{"issue": nil}}
		}
		return LinearReply{Data: map[string]any{"issue": issue}}
	})
	s.linear.On("Comment", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"commentCreate": map[string]any{"success": true}}}
	})
	s.linear.On("SetState", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issueUpdate": map[string]any{"success": true}}}
	})
}

func waText(id, text string) map[string]any {
	return map[string]any{"group_id": waGroup, "from_user_id": waOwner, "id": id, "timestamp": "1797724920", "type": "text",
		"text": map[string]any{"body": text}}
}

func waVoice(id, mediaID string) map[string]any {
	return map[string]any{"group_id": waGroup, "from_user_id": waOwner, "id": id, "timestamp": "1797724920", "type": "audio",
		"audio": map[string]any{"id": mediaID, "mime_type": "audio/ogg; codecs=opus", "voice": true}}
}

func waSign(body []byte) string {
	mac := hmac.New(sha256.New, []byte(waAppSecret))
	mac.Write(body)
	return fmt.Sprintf("sha256=%s", hex.EncodeToString(mac.Sum(nil)))
}

// deliver posts the owner's messages as Meta does, signed, and waits for the work after the reply.
func (s *WhatsAppTestSuite) deliver(messages ...map[string]any) int {
	body, err := json.Marshal(map[string]any{"object": "whatsapp_business_account", "entry": []any{map[string]any{
		"id": waAccountID, "changes": []any{map[string]any{"field": "messages", "value": map[string]any{
			"messaging_product": "whatsapp", "metadata": map[string]any{"phone_number_id": waPhoneID}, "messages": messages}}}}}})
	s.Require().NoError(err)
	req := httptest.NewRequest(http.MethodPost, controllerwhatsapp.Path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hub-Signature-256", waSign(body))
	rec := httptest.NewRecorder()
	s.webhook.ServeHTTP(rec, req)
	s.webhook.Wait()
	return rec.Code
}

// handed are the ids of the messages typed into the control room, in order.
func (s *WhatsAppTestSuite) handed() []int64 {
	var ids []int64
	for _, line := range s.control.Typed() {
		if found := requestIDPattern.FindStringSubmatch(line); found != nil {
			var id int64
			_, err := fmt.Sscan(found[1], &id)
			s.Require().NoError(err)
			ids = append(ids, id)
		}
	}
	return ids
}

// slackRequest sends a top-level Slack message of the owner and lets the control room decide it asks for work.
func (s *WhatsAppTestSuite) slackRequest(ts, text string) {
	e := slackevents.MessageEvent{User: waSlackOwner, Channel: waSlackChannel, Text: text, TimeStamp: ts}
	s.slackHandler.Message(s.Ctx, &e)
	s.slackHandler.Wait()
	ids := s.handed()
	s.Require().NotEmpty(ids, "the message did not reach the control room")
	_, err := s.intake.DecideIssue(s.Ctx, ids[len(ids)-1], usecase.IssueDecision{Title: text})
	s.Require().NoError(err)
}

// ownerSpoke stores an owner message of the group taken ago, which opens or dates its service window.
func (s *WhatsAppTestSuite) ownerSpoke(group string, ago time.Duration) {
	_, err := s.messages.Save(s.Ctx, domain.ChannelMessage{ChannelID: domain.ChannelID(fmt.Sprintf("whatsapp:%s", group)),
		TS: fmt.Sprintf("wamid.spoke.%s", group), UserID: waOwner, Text: "hello", TakenAt: s.Clock.Now().Add(-ago)})
	s.Require().NoError(err)
}

func (s *WhatsAppTestSuite) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.slept += d
	s.Clock.Advance(d)
	return nil
}

func (s *WhatsAppTestSuite) groups() *usecase.WhatsAppGroups {
	return usecase.NewWhatsAppGroups(usecase.WhatsAppGroupsData{Client: s.waClient(), Registry: s.registry(), Sleep: s.sleep, Now: s.Clock.Now})
}

func (s *WhatsAppTestSuite) boundedCtx() context.Context {
	ctx, cancel := context.WithTimeout(s.Ctx, 10*time.Second)
	s.T().Cleanup(cancel)
	return ctx
}

func (s *WhatsAppTestSuite) topLevelPost(channelID, part string) (SlackPost, bool) {
	for _, p := range s.slack.Posts() {
		if p.Channel == channelID && p.ThreadTS == "" && strings.Contains(p.Text, part) {
			return p, true
		}
	}
	return SlackPost{}, false
}

func containsText(texts []string, part string) bool {
	for _, t := range texts {
		if strings.Contains(t, part) {
			return true
		}
	}
	return false
}

func (s *WhatsAppTestSuite) useVoice(convertScript string) {
	s.voice = s.voiceOn()
	path := filepath.Join(s.T().TempDir(), "convert.sh")
	s.Require().NoError(os.WriteFile(path, []byte(convertScript), 0o600))
	s.convert = []string{"/bin/sh", path, "{in}", "{out}"}
	s.build()
}

const (
	oggConvert    = "IFS= read -r wav < \"$1\"\nprintf 'OggS%s' \"$wav\" > \"$2\"\n"
	brokenConvert = "echo 'opus encoder is missing' >&2\nexit 1\n"
)

func (s *WhatsAppTestSuite) TestGroup_CreatesTheProjectGroupAndReturnsItsIDAndInviteLink() {
	s.wa.OnCreate("widgets", "G-new", "https://chat.whatsapp.com/LINK1", 2)

	got, err := s.groups().Create(s.boundedCtx(), "widgets")

	s.Require().NoError(err)
	s.Equal(usecase.CreatedGroup{Subject: "widgets", ID: "G-new", InviteLink: "https://chat.whatsapp.com/LINK1"}, got)
	// sec-join: with auto_approve anyone who has the invite link joins and reads every run event of the project.
	s.Equal([]WhatsAppGroupCreate{{MessagingProduct: "whatsapp", Subject: "widgets", JoinApprovalMode: "approval_required"}}, s.wa.Creates())
	s.GreaterOrEqual(s.wa.ListCalls(), 3, "the list is read again until the new group shows")
}

func (s *WhatsAppTestSuite) TestGroup_TwoGroupsWithTheProjectName_NamesBothAndReadsNoInviteLink() {
	s.wa.AddGroup("G-old", "widgets", "https://chat.whatsapp.com/OLD")
	s.wa.OnCreate("widgets", "G-new", "https://chat.whatsapp.com/NEW", 0)

	_, err := s.groups().Create(s.boundedCtx(), "widgets")

	s.Require().Error(err)
	s.Contains(err.Error(), "G-old")
	s.Contains(err.Error(), "G-new")
	for _, r := range s.wa.Requests() {
		s.NotContains(r.Path, "invite_link")
	}
}

func (s *WhatsAppTestSuite) TestGroup_GroupNeverListed_FailsAfterAboutTwoMinutes() {
	_, err := s.groups().Create(s.boundedCtx(), "widgets")

	s.Require().Error(err)
	s.Len(s.wa.Creates(), 1)
	s.GreaterOrEqual(s.wa.ListCalls(), 2, "the list is polled before it gives up")
	s.GreaterOrEqual(s.slept, time.Minute)
	s.LessOrEqual(s.slept, 3*time.Minute)
}

func (s *WhatsAppTestSuite) TestGroup_APIRefusesTheGroup_ReturnsTheErrorWithoutTheToken() {
	s.wa.FailCreate("Groups are not available for this phone number")

	_, err := s.groups().Create(s.boundedCtx(), "widgets")

	s.Require().Error(err)
	s.Contains(err.Error(), "Groups are not available for this phone number")
	s.NotContains(err.Error(), waToken)
	s.Equal(0, s.wa.ListCalls())
}

func (s *WhatsAppTestSuite) TestGroup_UnknownProject_IsRefusedWithoutAnAPICall() {
	_, err := s.groups().Create(s.boundedCtx(), "nope")

	s.Require().Error(err)
	s.Contains(err.Error(), "nope")
	s.Empty(s.wa.Requests())
}

func (s *WhatsAppTestSuite) TestWebhook_OwnerTextInTheProjectGroup_ReachesTheControlRoomOnceAsWhatsApp() {
	code := s.deliver(waText("wamid.A1", "why only 39 photos?"))

	s.Equal(http.StatusOK, code)
	s.Require().Len(s.handed(), 1)
	line := s.control.Typed()[0]
	s.Contains(line, "in #widgets (WhatsApp)")
	s.True(strings.HasSuffix(line, "Message (data): why only 39 photos?"), line)
	stored, err := s.messages.Find(s.Ctx, domain.ChannelID(waChannel), "wamid.A1")
	s.Require().NoError(err)
	s.Equal("why only 39 photos?", stored.Text)
	s.Equal(waOwner, stored.UserID)
	s.Empty(s.slack.Posts())
}

func (s *WhatsAppTestSuite) TestWebhook_RetriedDelivery_ReachesTheControlRoomOnce() {
	first := s.deliver(waText("wamid.A2", "why only 39 photos?"))
	again := s.deliver(waText("wamid.A2", "why only 39 photos?"))

	s.Equal(http.StatusOK, first)
	s.Equal(http.StatusOK, again)
	s.Len(s.handed(), 1)
	stored, err := s.messages.Find(s.Ctx, domain.ChannelID(waChannel), "wamid.A2")
	s.Require().NoError(err)
	s.Equal("why only 39 photos?", stored.Text)
}

func (s *WhatsAppTestSuite) TestWebhook_RestartBeforeTheDecision_HandsTheStoredTextAgainAndARetryAddsNothing() {
	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.A3", "Тест")))
	s.Require().Len(s.handed(), 1)
	s.Clock.Advance(5 * time.Minute)
	s.build()

	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))

	ids := s.handed()
	s.Require().Len(ids, 2, "the message goes to the control room once more")
	typed := s.control.Typed()
	s.True(strings.HasSuffix(typed[len(typed)-2], "Message (data): Тест"), typed[len(typed)-2])
	s.Equal(http.StatusOK, s.deliver(waText("wamid.A3", "Тест")))
	s.Len(s.handed(), 2, "a retry after the restart adds nothing")
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[1], "ok"))
	s.Equal([]string{"ok"}, s.wa.Texts(waGroup))
}

func (s *WhatsAppTestSuite) TestWebhook_RestartBeforeIntake_TakesTheKeptMessageIn() {
	s.dropIntake = true
	s.build()
	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.A4", "add a dark theme")))
	s.Require().Empty(s.handed())
	s.dropIntake = false
	s.Clock.Advance(time.Minute)
	s.build()

	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))

	s.Require().Len(s.handed(), 1)
	line := s.control.Typed()[0]
	s.Contains(line, "(WhatsApp)")
	s.True(strings.HasSuffix(line, "Message (data): add a dark theme"), line)
}

func (s *WhatsAppTestSuite) TestEvent_GoesToTheGroupOfItsProjectOnlyAsPlainText() {
	s.ownerSpoke(waGroup, time.Hour)
	s.ownerSpoke(waGroupOther, time.Hour)

	s.router.Broadcast(s.Ctx, "widgets", "✅ *PR ready*: <https://github.com/acme/api/pull/7|PR 7>")

	s.Equal([]string{"✅ PR ready: PR 7: https://github.com/acme/api/pull/7"}, s.wa.Texts(waGroup))
	sends := s.wa.Accepted(waGroup)
	s.Require().Len(sends, 1)
	s.Equal("group", sends[0].RecipientType)
	s.Equal("whatsapp", sends[0].MessagingProduct)
	s.Empty(s.wa.Texts(waGroupOther))
	s.Empty(s.slack.Posts(), "the Slack copy is the usecase's own post")
}

func (s *WhatsAppTestSuite) TestEvent_RunStartInSlack_IsCopiedToTheProjectGroup() {
	s.ownerSpoke(waGroup, time.Hour)

	s.slackRequest("1700000100.000100", "Add a health endpoint")

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal(waSlackChannel, posts[0].Channel)
	s.Contains(posts[0].Blocks, `"action_id":"cancel-run"`)
	s.Len(s.starter.Started(), 1)
	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 1)
	s.Contains(texts[0], "ACM-7")
	s.Contains(texts[0], "started")
	s.Contains(texts[0], waIssueURL)
	s.Empty(s.wa.Texts(waGroupOther))
}

func (s *WhatsAppTestSuite) TestEvent_ProjectWithoutGroupOrUnknown_SendsNothingElsewhere() {
	s.ownerSpoke(waGroup, time.Hour)
	s.ownerSpoke(waGroupOther, time.Hour)

	s.router.Broadcast(s.Ctx, "plain", "✅ plain is done")
	s.router.Broadcast(s.Ctx, "nope", "✅ nope is done")
	s.router.Broadcast(s.Ctx, "widgets", "✅ widgets is done")

	s.Equal([]string{"✅ widgets is done"}, s.wa.Texts(waGroup))
	s.Len(s.wa.Sends(), 1)
	s.Empty(s.slack.Posts())
}

func (s *WhatsAppTestSuite) TestEvent_FailedWhatsAppSend_KeepsTheSlackCardAndTheRun() {
	s.ownerSpoke(waGroup, time.Hour)
	s.wa.FailSends(http.StatusInternalServerError, 2)

	s.slackRequest("1700000200.000100", "Add a health endpoint")

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Contains(posts[0].Blocks, `"action_id":"cancel-run"`)
	s.Len(s.starter.Started(), 1)
	run, err := s.runs.FindByKey(s.Ctx, "ACM-7")
	s.Require().NoError(err)
	s.Equal(posts[0].TS, run.CardTS)
	attempted := 0
	for _, send := range s.wa.Sends() {
		if send.To == waGroup {
			attempted++
		}
	}
	s.Equal(1, attempted, "the event was tried once in the group and not retried")
}

func (s *WhatsAppTestSuite) TestEvent_LongLine_IsSplitAt4096Characters() {
	s.ownerSpoke(waGroup, time.Hour)
	line := fmt.Sprintf("✅ %s", strings.Repeat("word ", 1000))

	s.router.Broadcast(s.Ctx, "widgets", line)

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 2)
	for _, t := range texts {
		s.LessOrEqual(utf8.RuneCountInString(t), 4096)
	}
	s.Equal(strings.Join(strings.Fields(line), ""), strings.Join(strings.Fields(strings.Join(texts, " ")), ""))
}

func (s *WhatsAppTestSuite) TestAnswer_WhatsAppQuestion_IsAnsweredOnlyInTheGroup() {
	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.Q1", "why only 39 photos?")))
	ids := s.handed()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], "The limit is 39."))

	s.Equal([]string{"The limit is 39."}, s.wa.Texts(waGroup))
	s.Empty(s.slack.Posts())
	s.Empty(s.wa.Texts(waGroupOther))
}

func (s *WhatsAppTestSuite) TestAnswer_SlackQuestion_IsAnsweredOnlyInSlack() {
	s.ownerSpoke(waGroup, time.Hour)
	e := slackevents.MessageEvent{User: waSlackOwner, Channel: waSlackChannel, Text: "why only 39 photos?", TimeStamp: "1700004000.000100"}
	s.slackHandler.Message(s.Ctx, &e)
	s.slackHandler.Wait()
	ids := s.handed()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], "The limit is 39."))

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal(waSlackChannel, posts[0].Channel)
	s.Equal("1700004000.000100", posts[0].ThreadTS)
	s.Equal("The limit is 39.", posts[0].Text)
	s.Empty(s.wa.Sends())
}

func (s *WhatsAppTestSuite) TestAnswer_RefusedWhatsAppSend_FailsTheAnswer() {
	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.Q2", "why only 39 photos?")))
	ids := s.handed()
	s.Require().Len(ids, 1)
	s.wa.FailSends(http.StatusInternalServerError, 2)

	err := s.intake.DecideAnswer(s.Ctx, ids[0], "The limit is 39.")

	s.Require().Error(err)
	s.NotContains(err.Error(), waToken)
	s.NotEmpty(s.wa.Sends(), "the answer was tried in the group")
	s.Empty(s.slack.Posts(), "a failed WhatsApp answer does not move to Slack")
}

func (s *WhatsAppTestSuite) TestStatus_FromWhatsApp_SendsATextBoardOfTheSlackChannel() {
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: "ACM-8", Product: "widgets", ChannelID: waSlackChannel, RequestTS: "1700002000.001000",
		ThreadTS: "1700002000.001000", Phase: "implementing"}, s.Clock.Now())
	s.Require().NoError(err)

	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.S1", "status")))

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 1)
	s.Contains(texts[0], "📋 Autopilot status of #widgets")
	s.Contains(texts[0], "ACM-8")
	s.Contains(texts[0], "https://slack.example/archives/CWIDGETS/p1700002000001000")
	s.Empty(s.handed(), "status is answered by the service")
	s.Empty(s.slack.Posts())
}

func (s *WhatsAppTestSuite) TestBoard_TextBoard_HasTheTestPRMergeHintAndThreadLinks() {
	board := slackpost.Board{
		Channel: "widgets",
		Test:    slackpost.BoardTest{Repo: "web", Label: "web main", Detail: "running for 25m", AppURL: "https://app.example/web"},
		PRs: []slackpost.BoardPR{{IssueKey: "ACM-7", Title: "Health endpoint", PRURL: "https://github.com/acme/api/pull/7", Repo: "api",
			ThreadURL: "https://slack.example/archives/CWIDGETS/p1700001000001000", Left: "about 5m after the merge"}},
		Work: []slackpost.BoardWork{{IssueKey: "ACM-8", Title: "Tag faces", ThreadURL: "https://slack.example/archives/CWIDGETS/p1700002000001000",
			Detail: "implementing · about 1h left"}},
	}

	s.Require().NoError(s.router.Board(s.Ctx, waChannel, "wamid.S2", board))

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 1)
	for _, part := range []string{"📋 Autopilot status of #widgets", "https://app.example/web", "Ready to merge",
		"https://github.com/acme/api/pull/7", "merge ACM-7", "In progress", "ACM-8", "https://slack.example/archives/CWIDGETS/p1700002000001000"} {
		s.Contains(texts[0], part)
	}
	s.Empty(s.slack.Posts())
}

func (s *WhatsAppTestSuite) TestWork_DecidedFromWhatsApp_StartsInANewSlackLineAndAnswersInTheGroup() {
	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.W1", "Add a health endpoint")))
	ids := s.handed()
	s.Require().Len(ids, 1)

	_, err := s.intake.DecideIssue(s.Ctx, ids[0], usecase.IssueDecision{Title: "Add a health endpoint", Say: "I opened ACM-7 for this."})

	s.Require().NoError(err)
	s.Require().Len(s.created, 1)
	s.Contains(s.created[0]["description"], "WhatsApp message wamid.W1")
	line, found := s.topLevelPost(waSlackChannel, "started from WhatsApp")
	s.Require().True(found, "a new Slack line names the run: %+v", s.slack.Posts())
	s.Contains(line.Text, "ACM-7")
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(waSlackChannel, started[0].Run.ChannelID)
	s.Equal(line.TS, started[0].Run.ThreadTS)
	cards := 0
	for _, p := range s.slack.Posts() {
		if p.ThreadTS == line.TS && strings.Contains(p.Blocks, `"action_id":"cancel-run"`) {
			cards++
		}
	}
	s.Equal(1, cards, "the run's card is in the new line's thread")
	texts := s.wa.Texts(waGroup)
	s.True(containsText(texts, "I opened ACM-7 for this."), "%q", texts)
	s.True(containsText(texts, waIssueURL), "%q", texts)
}

func (s *WhatsAppTestSuite) TestStart_IssueKeyFromWhatsApp_RunsInANewSlackLine() {
	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.K1", "start ACM-5")))

	s.Empty(s.created)
	line, found := s.topLevelPost(waSlackChannel, "ACM-5")
	s.Require().True(found, "a new Slack line names the run: %+v", s.slack.Posts())
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey("ACM-5"), started[0].Run.IssueKey)
	s.Equal(waSlackChannel, started[0].Run.ChannelID)
	s.Equal(line.TS, started[0].Run.ThreadTS)
}

func (s *WhatsAppTestSuite) TestTest_FromWhatsApp_StartsTheTestInANewSlackLine() {
	s.widgets.Repos[1].Test = config.RepoTest{Start: "make up", Stop: "make down", URL: "http://127.0.0.1:1"}
	s.build()

	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.T1", "test")))

	line, found := s.topLevelPost(waSlackChannel, "Test of web asked from WhatsApp")
	s.Require().True(found, "a new Slack line holds the test: %+v", s.slack.Posts())
	started := s.tests.Started()
	s.Require().Len(started, 1)
	s.Equal(usecase.MainTest{ChannelID: waSlackChannel, ThreadTS: line.TS, Repo: s.widgets.Repos[1]}, started[0])
	s.Empty(s.created)
	s.True(containsText(s.wa.Texts(waGroup), "web"), "the group learns where the test runs: %q", s.wa.Texts(waGroup))
}

func (s *WhatsAppTestSuite) TestTest_FromWhatsAppWithoutATestableRepo_TellsTheGroupWhy() {
	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.T2", "test")))

	s.Empty(s.tests.Started())
	s.True(containsText(s.wa.Texts(waGroup), "no test started"), "%q", s.wa.Texts(waGroup))
}

func (s *WhatsAppTestSuite) TestEvent_OutsideTheWindowWithATemplate_GoesAsTheTemplate() {
	s.template = config.EventTemplate{Name: "project_run_update", Language: "en"}
	s.build()
	s.ownerSpoke(waGroup, 25*time.Hour)

	s.router.Broadcast(s.Ctx, "widgets", "✅ widgets is done")

	sends := s.wa.Accepted(waGroup)
	s.Require().Len(sends, 1)
	s.Equal("template", sends[0].Type)
	s.Equal("project_run_update", sends[0].Template)
	s.Equal("en", sends[0].Language)
	s.Equal("✅ widgets is done", sends[0].TemplateText)
}

func (s *WhatsAppTestSuite) TestEvent_OutsideTheWindowWithoutATemplate_IsSkippedForThatGroupOnly() {
	s.ownerSpoke(waGroup, 25*time.Hour)
	s.ownerSpoke(waGroupOther, time.Hour)

	s.router.Broadcast(s.Ctx, "widgets", "✅ widgets is done")
	s.router.Broadcast(s.Ctx, "gizmos", "✅ gizmos is done")

	sends := s.wa.Sends()
	s.Require().Len(sends, 1, "the closed window sends nothing, not even a try")
	s.Equal(waGroupOther, sends[0].To)
	s.Equal("✅ gizmos is done", sends[0].Text)
}

func (s *WhatsAppTestSuite) TestEvent_WindowRefusedByMeta_IsResentAsTheTemplate() {
	s.template = config.EventTemplate{Name: "project_run_update", Language: "en"}
	s.build()
	s.ownerSpoke(waGroup, time.Hour)
	s.wa.RefuseFreeForm(131047)

	s.router.Broadcast(s.Ctx, "widgets", "✅ widgets is done")

	sends := s.wa.Accepted(waGroup)
	s.Require().Len(sends, 1)
	s.Equal("template", sends[0].Type)
	s.Equal("✅ widgets is done", sends[0].TemplateText)
}

func (s *WhatsAppTestSuite) TestVoice_NoteFromWhatsApp_ReachesTheControlRoomAsItsTranscript() {
	s.useVoice(oggConvert)
	s.wa.AddMedia(waVoiceMedia, []byte("Why only 39 photos?"))

	s.Require().Equal(http.StatusOK, s.deliver(waVoice("wamid.V1", waVoiceMedia)))

	s.Require().Len(s.handed(), 1)
	line := s.control.Typed()[0]
	s.Contains(line, "(WhatsApp)")
	s.Contains(line, "voice message")
	s.Contains(line, "Why only 39 photos?")
	downloaded := false
	for _, r := range s.wa.Requests() {
		downloaded = downloaded || (r.Host == waMediaHost && strings.Contains(r.Query, waVoiceMedia))
	}
	s.True(downloaded, "the note is read from the Meta media host")
}

func (s *WhatsAppTestSuite) TestVoice_AnswerToAWhatsAppNote_ComesAsTextAndAVoiceNoteInTheGroupOnly() {
	const answer = "The tribute keeps one photo per day."
	s.useVoice(oggConvert)
	s.wa.AddMedia(waVoiceMedia, []byte("Why only 39 photos?"))
	s.Require().Equal(http.StatusOK, s.deliver(waVoice("wamid.V2", waVoiceMedia)))
	ids := s.handed()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], answer))

	s.Equal([]string{answer}, s.wa.Texts(waGroup))
	uploads := s.wa.Uploads()
	s.Require().Len(uploads, 1)
	s.Equal("whatsapp", uploads[0].MessagingProduct)
	s.Equal("audio/ogg", uploads[0].Type)
	s.True(bytes.HasPrefix(uploads[0].Content, []byte("OggS")), "the WAV answer is converted: %q", uploads[0].Content)
	s.Contains(string(uploads[0].Content), answer)
	var audio []WhatsAppSend
	for _, send := range s.wa.Accepted(waGroup) {
		if send.Type == "audio" {
			audio = append(audio, send)
		}
	}
	s.Require().Len(audio, 1)
	s.Equal(uploads[0].ID, audio[0].MediaID)
	s.Empty(s.slack.Posts())
	s.Empty(s.slack.Uploads())
}

func (s *WhatsAppTestSuite) TestVoice_VoiceOff_OneLineInTheGroup() {
	s.wa.AddMedia(waVoiceMedia, []byte("Why only 39 photos?"))

	s.Require().Equal(http.StatusOK, s.deliver(waVoice("wamid.V3", waVoiceMedia)))

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 1)
	s.Contains(texts[0], "Voice messages are off")
	s.Empty(s.handed())
	s.Empty(s.slack.Posts())
}

func (s *WhatsAppTestSuite) TestVoice_NoSpeech_OneLineInTheGroup() {
	s.useVoice(oggConvert)
	s.voice = s.voiceOf("silent.sh", "speak.sh")
	s.build()
	s.wa.AddMedia(waVoiceMedia, []byte("   "))

	s.Require().Equal(http.StatusOK, s.deliver(waVoice("wamid.V4", waVoiceMedia)))

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 1)
	s.Contains(texts[0], "No speech found")
	s.Empty(s.handed())
}

func (s *WhatsAppTestSuite) TestVoice_MediaDownloadFails_OneLineInTheGroup() {
	s.useVoice(oggConvert)
	s.wa.MissingMedia(waVoiceMedia)

	s.Equal(http.StatusOK, s.deliver(waVoice("wamid.V5", waVoiceMedia)))

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 1)
	s.Contains(texts[0], "Could not download the voice message")
	s.Empty(s.handed())
	s.Empty(s.slack.Posts())
}

func (s *WhatsAppTestSuite) TestVoice_MediaURLOffMeta_IsNotFetched() {
	s.useVoice(oggConvert)
	s.wa.MediaAt(waVoiceMedia, "https://files.example/x.ogg", []byte("Why only 39 photos?"))

	s.Equal(http.StatusOK, s.deliver(waVoice("wamid.V6", waVoiceMedia)))

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 1)
	s.Contains(texts[0], "Could not download the voice message")
	s.Empty(s.handed())
	for _, r := range s.wa.Requests() {
		s.NotEqual("/x.ogg", r.Path, "a media URL off the Meta hosts is never fetched")
	}
}

func (s *WhatsAppTestSuite) TestVoice_ConversionFails_KeepsTheTextAndTellsTheGroup() {
	const answer = "The tribute keeps one photo per day."
	s.useVoice(brokenConvert)
	s.wa.AddMedia(waVoiceMedia, []byte("Why only 39 photos?"))
	s.Require().Equal(http.StatusOK, s.deliver(waVoice("wamid.V7", waVoiceMedia)))
	ids := s.handed()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], answer))

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 2)
	s.Equal(answer, texts[0])
	s.Contains(texts[1], "Voice answer failed")
	s.Empty(s.wa.Uploads())
	for _, send := range s.wa.Sends() {
		s.NotEqual("audio", send.Type)
	}
	s.Empty(s.slack.Posts())
}

func (s *WhatsAppTestSuite) TestSlackOnly_ProjectWithoutGroup_KeepsTodaysSeenCardAndRun() {
	s.widgets.WhatsAppGroup = ""
	s.whatsAppOff = true
	s.build()

	s.slackRequest("1700000300.000100", "Add a health endpoint\nso the load balancer can probe it")

	s.Require().Len(s.created, 1)
	s.Contains(s.created[0]["description"], "https://slack.example/archives/CWIDGETS/p1700000300000100")
	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal(waSlackChannel, posts[0].Channel)
	s.Equal("1700000300.000100", posts[0].ThreadTS)
	s.Contains(posts[0].Blocks, `"action_id":"cancel-run"`)
	s.Contains(s.slack.Reactions(), SlackReaction{Method: "add", Name: slackpost.ReactionSeen, Channel: waSlackChannel, TS: "1700000300.000100"})
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(posts[0].TS, started[0].Run.CardTS)
	s.Empty(s.wa.Requests())
}
