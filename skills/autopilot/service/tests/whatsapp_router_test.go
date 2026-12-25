package tests

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const routerThread = "1700000000.000001"

// The router now stands between every use case and Slack: a call it drops or sends to WhatsApp breaks Slack.
func (s *WhatsAppTestSuite) TestRouter_SlackChannel_EveryCallReachesSlackAndNoneWhatsApp() {
	s.slack.Messages = map[string]string{waSlackChannel + "|1700000000.000009": "Add a health endpoint"}

	s.Require().NoError(s.router.React(s.Ctx, waSlackChannel, routerThread, "eyes"))
	s.Require().NoError(s.router.Unreact(s.Ctx, waSlackChannel, routerThread, "eyes"))
	cardTS, err := s.router.Card(s.Ctx, waSlackChannel, routerThread, slackpost.Card{IssueKey: "ACM-7", Title: "Health endpoint", URL: waIssueURL})
	s.Require().NoError(err)
	bugTS, err := s.router.BugCard(s.Ctx, waSlackChannel, slackpost.BugCard{IssueKey: "ACM-7", URL: waIssueURL, Number: 1,
		Summary: "The button does nothing", ThreadTS: routerThread})
	s.Require().NoError(err)
	s.Require().NoError(s.router.CloseBugCard(s.Ctx, waSlackChannel, bugTS, "The button does nothing", "fixed"))
	s.Require().NoError(s.router.Board(s.Ctx, waSlackChannel, routerThread, slackpost.Board{Channel: "widgets"}))
	s.Require().NoError(s.router.CloseBoardRow(s.Ctx, slackpost.BoardRow{ChannelID: waSlackChannel, TS: routerThread, BlockID: "pr-ACM-7"}, "merged"))
	s.Require().NoError(s.router.Audio(s.Ctx, waSlackChannel, routerThread, "answer.wav", []byte("RIFF-answer")))
	file, err := s.router.Download(s.Ctx, s.slack.AddFile("note.txt", []byte("the slack file")))
	s.Require().NoError(err)
	read, err := s.router.Message(s.Ctx, waSlackChannel, "1700000000.000009")
	s.Require().NoError(err)

	reactions := s.slack.Reactions()
	s.Require().Len(reactions, 2)
	s.Equal([]string{"add", "remove"}, []string{reactions[0].Method, reactions[1].Method})
	s.Equal(waSlackChannel, reactions[0].Channel)
	var cardPosted, bugPosted bool
	for _, p := range s.slack.Posts() {
		s.Equal(waSlackChannel, p.Channel)
		cardPosted = cardPosted || (p.TS == cardTS && strings.Contains(p.Blocks, "ACM-7"))
		bugPosted = bugPosted || p.TS == bugTS
	}
	s.True(cardPosted, "the run card is a Slack card: %+v", s.slack.Posts())
	s.True(bugPosted, "the bug card is a Slack card: %+v", s.slack.Posts())
	s.Len(s.slack.Updates(), 2, "the bug card and the board row are redrawn in Slack")
	s.Require().Len(s.slack.Uploads(), 1)
	s.Equal("answer.wav", s.slack.Uploads()[0].Name)
	s.Equal([]byte("the slack file"), file)
	s.Equal("Add a health endpoint", read.Text)
	s.Empty(s.wa.Sends(), "no Slack call goes to WhatsApp")
}

func (s *WhatsAppTestSuite) TestRouter_WhatsAppChannel_CardIsItsTextAndSlackOnlyCallsAreRefused() {
	_, err := s.messages.Save(s.Ctx, domain.ChannelMessage{ChannelID: waChannel, TS: "wamid.R1", UserID: waOwner, Text: "voice",
		Files: []domain.ChannelFile{{Name: "voice.ogg", Mimetype: "audio/ogg", URL: waVoiceMedia}}, TakenAt: s.Clock.Now()})
	s.Require().NoError(err)

	_, err = s.router.Card(s.Ctx, waChannel, "", slackpost.Card{IssueKey: "ACM-7", Title: "Health endpoint", URL: waIssueURL, State: "✅ done"})
	s.Require().NoError(err)
	read, err := s.router.Message(s.Ctx, waChannel, "wamid.R1")
	s.Require().NoError(err)
	_, replyErr := s.router.Reply(s.Ctx, waChannel, "wamid.R1", "wamid.R2")
	_, bugErr := s.router.BugCard(s.Ctx, waChannel, slackpost.BugCard{IssueKey: "ACM-7", Number: 1, Summary: "broken"})
	closeBugErr := s.router.CloseBugCard(s.Ctx, waChannel, "wamid.R1", "broken", "fixed")
	closeRowErr := s.router.CloseBoardRow(s.Ctx, slackpost.BoardRow{ChannelID: waChannel, TS: "wamid.R1", BlockID: "pr-ACM-7"}, "merged")

	s.Equal([]string{"ACM-7 Health endpoint\n" + waIssueURL + "\n✅ done"}, s.wa.Texts(waGroup))
	s.Equal(waOwner, read.UserID)
	s.Equal([]slackpost.File{{Name: "voice.ogg", Mimetype: "audio/ogg", URL: waVoiceMedia}}, read.Files)
	s.ErrorIs(replyErr, domain.ErrNotFound)
	for _, err := range []error{bugErr, closeBugErr, closeRowErr} {
		s.ErrorContains(err, "is not supported in whatsapp:G1")
	}
	s.NoError(s.router.React(s.Ctx, waChannel, "wamid.R1", "eyes"), "a group gets no reaction and no error")
	s.NoError(s.router.Unreact(s.Ctx, waChannel, "wamid.R1", "eyes"))
	s.Empty(s.slack.Posts())
	s.Empty(s.slack.Updates())
	s.Empty(s.slack.Reactions(), "no WhatsApp call goes to Slack")
}

func (s *WhatsAppTestSuite) TestBoard_EmptyBoardAndAClosedPR_AreSaidInText() {
	s.Require().NoError(s.router.Board(s.Ctx, waChannel, "", slackpost.Board{Channel: "widgets"}))
	s.Require().NoError(s.router.Board(s.Ctx, waChannel, "", slackpost.Board{Channel: "widgets", PRs: []slackpost.BoardPR{
		{IssueKey: "ACM-7", Title: "Health endpoint", PRURL: "https://github.com/acme/api/pull/7", State: "merged"}}}))

	texts := s.wa.Texts(waGroup)
	s.Require().Len(texts, 2)
	s.Contains(texts[0], "Nothing runs")
	s.Contains(texts[1], "https://github.com/acme/api/pull/7 · merged")
	s.NotContains(texts[1], "reply: merge ACM-7", "a merged PR asks for no merge")
}

// A second start of an issue from the group must not start a second run of it.
func (s *WhatsAppTestSuite) TestStart_IssueKeyThatHasARunFromWhatsApp_StartsNoSecondRunAndTellsTheGroup() {
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: "ACM-5", Product: "widgets", ChannelID: waSlackChannel, RequestTS: "1700002000.001000",
		ThreadTS: "1700002000.001000", Phase: "implementing"}, s.Clock.Now())
	s.Require().NoError(err)

	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.K2", "start ACM-5")))

	s.Empty(s.starter.Started())
	_, found := s.topLevelPost(waSlackChannel, "ACM-5")
	s.False(found, "no new Slack line: %+v", s.slack.Posts())
	s.True(containsText(s.wa.Texts(waGroup), "ACM-5 has a run already"), "%q", s.wa.Texts(waGroup))
}

// A retried test command must not start a second test.
func (s *WhatsAppTestSuite) TestTest_RetriedTestCommandFromWhatsApp_StartsOneTest() {
	s.widgets.Repos[1].Test = config.RepoTest{Start: "make up", Stop: "make down", URL: "http://127.0.0.1:1"}
	s.build()

	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.T3", "test")))
	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.T3", "test")))

	s.Len(s.tests.Started(), 1)
}

// A service without whatsapp settings must refuse a WhatsApp send, not crash on the missing client.
func (s *WhatsAppTestSuite) TestRouter_WhatsAppOff_RefusesEveryWhatsAppCall() {
	s.whatsAppOff = true
	s.build()

	threadErr := s.router.Thread(s.Ctx, waChannel, "", "hello")
	_, downloadErr := s.router.Download(s.Ctx, waVoiceMedia)
	audioErr := s.router.Audio(s.Ctx, waChannel, "", "answer.wav", []byte("RIFF"))

	for _, err := range []error{threadErr, downloadErr, audioErr} {
		s.ErrorContains(err, "WhatsApp is off")
	}
	s.Empty(s.wa.Requests())
}

func (s *WhatsAppTestSuite) TestVoice_AnswerWithoutAConverter_IsRefusedBeforeAnyUpload() {
	err := s.router.Audio(s.Ctx, waChannel, "", "answer.wav", []byte("RIFF"))

	s.ErrorContains(err, "whatsapp.convert_audio is not set")
	s.Empty(s.wa.Uploads())
}

// A store failure must be an error, never "stored already", "not found" or "no window": each of those drops a message.
func (s *WhatsAppTestSuite) TestChannelMessageStore_FailedReadOrWrite_IsAnErrorNotAnAnswer() {
	stopped, stop := context.WithCancel(s.Ctx)
	stop()

	fresh, saveErr := s.messages.Save(stopped, domain.ChannelMessage{ChannelID: waChannel, TS: "wamid.F1", UserID: waOwner, Text: "hello",
		TakenAt: s.Clock.Now()})
	_, findErr := s.messages.Find(stopped, waChannel, "wamid.F1")
	_, lastErr := s.messages.LastTakenAt(stopped, waChannel)
	_, missingErr := s.messages.Find(s.Ctx, waChannel, "wamid.never")

	s.False(fresh)
	for _, err := range []error{saveErr, findErr, lastErr} {
		s.Require().Error(err)
		s.NotErrorIs(err, domain.ErrNotFound)
	}
	s.ErrorIs(missingErr, domain.ErrNotFound)
}

// Without the service window the router cannot know whether free-form text is allowed, so it sends nothing.
func (s *WhatsAppTestSuite) TestEvent_StoreFailsToReadTheWindow_SendsNothingToTheGroup() {
	s.ownerSpoke(waGroup, time.Hour)
	stopped, stop := context.WithCancel(s.Ctx)
	stop()

	s.router.Broadcast(stopped, "widgets", "▶️ ACM-7 Health endpoint: run started.")
	_, readErr := s.router.Message(stopped, waChannel, "wamid.spoke.G1")

	s.Empty(s.wa.Sends())
	s.Error(readErr)
}

// A test without its Slack line has no thread for its bugs: it must not start, and the group learns why.
func (s *WhatsAppTestSuite) TestTest_FromWhatsAppWhenSlackRefusesTheTestLine_StartsNoTestAndTellsTheGroup() {
	s.widgets.Repos[1].Test = config.RepoTest{Start: "make up", Stop: "make down", URL: "http://127.0.0.1:1"}
	s.build()
	s.slack.RejectWith = "channel_not_found"

	s.Require().Equal(http.StatusOK, s.deliver(waText("wamid.T4", "test")))

	s.Empty(s.tests.Started())
	s.True(containsText(s.wa.Texts(waGroup), "no test started"), "%q", s.wa.Texts(waGroup))
}
