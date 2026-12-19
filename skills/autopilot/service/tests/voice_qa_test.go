package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gate/profile"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
	"github.com/sadensmol/autopilot/internal/voice"
)

const (
	webmClip = "audio/webm"
	runTS    = "1700001000.001000"
)

func (s *Suite) voiceScript(name string) string {
	path, err := filepath.Abs(filepath.Join("testdata", "voice", name))
	s.Require().NoError(err)
	return path
}

// voiceOf runs the fake speech commands through /bin/sh, so they need no exec bit and no PATH entry.
func (s *Suite) voiceOf(transcribe, speak string) *voice.Voice {
	return voice.New(voice.Commands{
		Transcribe: []string{"/bin/sh", s.voiceScript(transcribe), "{in}"},
		Speak:      []string{"/bin/sh", s.voiceScript(speak), "{out}"},
	})
}

func (s *Suite) voiceOn() *voice.Voice {
	return s.voiceOf("transcribe.sh", "speak.sh")
}

// hearWith builds the intake as newHandler does, with the voice commands v.
func (s *IntakeTestSuite) hearWith(v usecase.IVoice) {
	s.intake = usecase.NewIntake(usecase.IntakeData{
		BotUserID:       botUserID,
		Registry:        s.registry(),
		ChannelProducts: map[string]config.Project{channelID: s.product},
		RepoPath:        func(repo string) string { return filepath.Join(s.repoRoot, repo) },
		Linear:          linear.NewClient(s.linear.URL(), "fake-key", nil),
		Slack:           slackpost.NewPoster(s.slack.API()),
		Runs:            s.runStore(),
		Requests:        repository.NewIntakeRequest(s.DB),
		Starter:         s.starter,
		Replies:         s.replies,
		Tests:           s.tests,
		Board:           s.boards,
		Usable:          profile.Usable,
		AgtermWorkspace: "acme",
		Sessions:        s.control,
		FilesDir:        s.filesDir,
		Voice:           v,
		Now:             s.Clock.Now,
	})
	s.handler = controllerslack.NewHandler(s.Ctx, controllerslack.HandlerData{OwnerID: ownerID, ChannelIDs: []string{channelID}, Intake: s.intake})
}

// voiceClip makes a fake clip downloadable; its content is the words it speaks, which transcribe.sh prints.
func (s *IntakeTestSuite) voiceClip(name, mimetype, words string) slack.File {
	return slack.File{Name: name, Mimetype: mimetype, URLPrivateDownload: s.slack.AddFile(name, []byte(words))}
}

func voiceThreadReply(ts, threadTS string, clip slack.File) slackevents.MessageEvent {
	e := fileMessage(ts, "", clip)
	e.ThreadTimeStamp = threadTS
	return e
}

func lower(text string) string {
	return strings.ToLower(text)
}

func (s *IntakeTestSuite) TestVoice_TopLevelVoiceMessage_ReachesTheControlRoomAsItsTranscriptWithTheAudio() {
	const words = "Why does the tribute show only 39 photos?"
	s.hearWith(s.voiceOn())

	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, words)))

	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	s.Contains(typed[0], "Message (data): ")
	s.Contains(typed[0], words)
	s.Contains(typed[0], "voice message")
	ids := s.handedRequests()
	s.Require().Len(ids, 1)
	path := filepath.Join(s.filesDir, fmt.Sprintf("request-%d", ids[0]), "1-clip-1.webm")
	s.Contains(typed[0], "attached files: "+path)
	content, err := os.ReadFile(path)
	s.Require().NoError(err)
	s.Equal([]byte(words), content)
	s.Empty(s.plainPosts())
}

func (s *IntakeTestSuite) TestVoice_TypedTextWithAVoiceClip_HandsTheTypedTextThenTheTranscript() {
	s.hearWith(s.voiceOn())

	s.send(fileMessage(questionTS, "About the API:", s.voiceClip("clip-1.webm", webmClip, "add a health endpoint")))

	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	typedAt := strings.Index(typed[0], "About the API:")
	spokenAt := strings.Index(typed[0], "add a health endpoint")
	s.Require().GreaterOrEqual(typedAt, 0, typed[0])
	s.Require().GreaterOrEqual(spokenAt, 0, typed[0])
	s.Less(typedAt, spokenAt, typed[0])
	s.Contains(typed[0], "voice message")
}

func (s *IntakeTestSuite) TestVoice_Mp4Clip_IsTranscribedToo() {
	s.hearWith(s.voiceOn())

	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.m4a", "audio/mp4", "Show the open issues")))

	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	s.Contains(typed[0], "Message (data): ")
	s.Contains(typed[0], "Show the open issues")
}

func (s *IntakeTestSuite) TestVoice_VoiceReplyInATestThread_ReachesTheControlRoomAsItsTranscript() {
	s.testable("web")
	s.hearWith(s.voiceOn())
	s.send(ownerMessage(testThreadTS, "test"))

	s.send(voiceThreadReply("1700003000.000200", testThreadTS, s.voiceClip("clip-1.webm", webmClip, "The login button does nothing")))

	s.Require().Len(s.handedReplies(), 1)
	typed := s.control.Typed()
	s.Contains(typed[0], "in the test of web")
	s.Contains(typed[0], "Message (data): ")
	s.Contains(typed[0], "The login button does nothing")
	s.Contains(typed[0], "voice message")
	s.Empty(s.created)
	s.Zero(s.replies.Count())
}

func (s *IntakeTestSuite) TestVoice_VoiceReplyInADecidingRequestThread_ReachesTheControlRoomAsItsTranscript() {
	s.hearWith(s.voiceOn())
	s.send(ownerMessage(questionTS, "why does the tribute show only 39 photos?"))

	s.send(voiceThreadReply("1700004000.000200", questionTS, s.voiceClip("clip-1.webm", webmClip, "ok, show all of them then")))

	s.Require().Len(s.handedRequests(), 2)
	last := s.control.Typed()[2]
	s.Contains(last, "Earlier in the thread (data): why does the tribute show only 39 photos?")
	s.Contains(last, "ok, show all of them then")
	s.Contains(last, "voice message")
	s.Zero(s.replies.Count())
}

func (s *IntakeTestSuite) TestVoice_VoiceReplyInATestThreadThatCannotBeTranscribed_HandsNothingToTheControlRoom() {
	s.testable("web")
	s.hearWith(s.voiceOf("fail.sh", "speak.sh"))
	s.send(ownerMessage(testThreadTS, "test"))

	s.send(voiceThreadReply("1700003000.000200", testThreadTS, s.voiceClip("clip-1.webm", webmClip, "The login button does nothing")))

	s.Empty(s.handedReplies())
	posts := s.plainPosts()
	s.Require().Len(posts, 2)
	s.Equal(testThreadTS, posts[1].ThreadTS)
	s.Contains(posts[1].Text, "model file is corrupt")
	s.Empty(s.created)
}

func (s *IntakeTestSuite) TestVoice_AnswerToAVoiceMessage_IsPostedAsTextThenAsAudioOfTheSameText() {
	const answer = "The tribute keeps one photo per day."
	s.hearWith(s.voiceOn())
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Why does the tribute show only 39 photos?")))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], answer))

	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Equal(questionTS, posts[0].ThreadTS)
	s.Equal(answer, posts[0].Text)
	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.Equal(channelID, uploads[0].Channel)
	s.Equal(questionTS, uploads[0].ThreadTS)
	s.True(strings.HasSuffix(uploads[0].Name, ".wav"), uploads[0].Name)
	s.Contains(string(uploads[0].Content), answer)
	s.Equal(1, uploads[0].PostsBefore, "the text answer comes first")
}

func (s *IntakeTestSuite) TestVoice_AnswerToAVoiceReplyInATestThread_IsPostedAsTextThenAsAudio() {
	const answer = "It means the build failed."
	s.testable("web")
	s.hearWith(s.voiceOn())
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(voiceThreadReply("1700003000.000200", testThreadTS, s.voiceClip("clip-1.webm", webmClip, "What does the red banner mean?")))
	ids := s.handedReplies()
	s.Require().Len(ids, 1)
	before := len(s.slack.Posts())

	s.Require().NoError(s.intake.AnswerTestReply(s.Ctx, ids[0], answer))

	posts := s.slack.Posts()
	s.Require().Len(posts, before+1)
	s.Equal(answer, posts[before].Text)
	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.Equal(channelID, uploads[0].Channel)
	s.Equal(testThreadTS, uploads[0].ThreadTS)
	s.Contains(string(uploads[0].Content), answer)
	s.Equal(before+1, uploads[0].PostsBefore, "the text answer comes first")
}

func (s *IntakeTestSuite) TestVoice_TypedReplyAfterAVoiceAnswer_GetsATextOnlyAnswer() {
	s.hearWith(s.voiceOn())
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Why does the tribute show only 39 photos?")))
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, s.handedRequests()[0], "The tribute keeps one photo per day."))
	s.Require().Len(s.slack.Uploads(), 1)

	s.send(threadReply("1700004000.000200", questionTS, "and the videos?"))
	ids := s.handedRequests()
	s.Require().Len(ids, 2)
	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[1], "Videos are not in the tribute."))

	s.Len(s.plainPosts(), 2)
	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.NotContains(string(uploads[0].Content), "Videos are not in the tribute.")
}

func (s *IntakeTestSuite) TestVoice_IssueFromAVoiceMessage_QuotesTheTranscriptAndAttachesTheAudio() {
	const words = "Add a health endpoint to the API"
	uploads := s.onFileUpload("up-voice")
	s.hearWith(s.voiceOn())
	s.send(fileMessage("1700000100.000100", "", s.voiceClip("clip-1.webm", webmClip, words)))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.decideIssue(ids[0], usecase.IssueDecision{Title: "Add a health endpoint"}))

	s.Require().Len(s.created, 1)
	desc := s.created[0]["description"].(string)
	s.Contains(desc, "> "+words)
	s.Contains(desc, "- [clip-1.webm]("+s.linear.AssetURL("up-voice")+")")
	s.Equal([]byte(words), s.linear.Asset("up-voice"))
	s.Require().Len(*uploads, 1)
	s.Equal(webmClip, (*uploads)[0]["contentType"])
	s.Len(s.starter.Started(), 1)
}

func (s *IntakeTestSuite) TestVoice_IssueFromAVoiceReplyInTheThread_QuotesTheReplyTranscript() {
	s.onFileUpload("up-voice")
	s.hearWith(s.voiceOn())
	s.send(ownerMessage(questionTS, "why does the tribute show only 39 photos?"))
	s.send(voiceThreadReply("1700004000.000200", questionTS, s.voiceClip("clip-1.webm", webmClip, "show every photo of the person")))
	ids := s.handedRequests()
	s.Require().Len(ids, 2)

	s.Require().NoError(s.decideIssue(ids[1], usecase.IssueDecision{Title: "Show every photo in the tribute"}))

	s.Require().Len(s.created, 1)
	desc := s.created[0]["description"].(string)
	s.Contains(desc, "> why does the tribute show only 39 photos?")
	s.Contains(desc, "> show every photo of the person")
}

func (s *IntakeTestSuite) TestVoice_ClipThatCannotBeTranscribed_GetsOneLineWithTheReasonAndNothingElse() {
	s.hearWith(s.voiceOf("fail.sh", "speak.sh"))

	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Add a health endpoint")))

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal(questionTS, posts[0].ThreadTS)
	s.Contains(posts[0].Text, "model file is corrupt")
	s.Empty(s.control.Typed())
	s.Empty(s.created)
	s.Empty(s.starter.Started())
	s.Empty(s.slack.Uploads())
}

func (s *IntakeTestSuite) TestVoice_ClipWithoutSpeech_GetsOneLineThatSaysSo() {
	s.hearWith(s.voiceOf("silent.sh", "speak.sh"))

	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "")))

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal(questionTS, posts[0].ThreadTS)
	s.Contains(lower(posts[0].Text), "no speech")
	s.Empty(s.control.Typed())
	s.Empty(s.created)
}

func (s *IntakeTestSuite) TestVoice_RunThreadClipThatCannotBeTranscribed_ReachesNoRunSession() {
	s.request(ownerMessage(runTS, "Add a health endpoint"))
	s.hearWith(s.voiceOf("fail.sh", "speak.sh"))

	s.send(voiceThreadReply("1700001000.002000", runTS, s.voiceClip("clip-1.webm", webmClip, "When is the PR ready?")))

	s.Zero(s.replies.Count())
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Equal(runTS, posts[0].ThreadTS)
	s.Contains(posts[0].Text, "model file is corrupt")
}

func (s *IntakeTestSuite) TestVoice_SpeechFails_TextAnswerIsPostedWithOneFailureLine() {
	const answer = "The tribute keeps one photo per day."
	s.hearWith(s.voiceOf("transcribe.sh", "fail.sh"))
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Why only 39 photos?")))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], answer))

	posts := s.plainPosts()
	s.Require().Len(posts, 2)
	s.Equal(answer, posts[0].Text)
	s.Equal(questionTS, posts[1].ThreadTS)
	s.Contains(lower(posts[1].Text), "voice answer failed")
	s.Empty(s.slack.Uploads())
	s.ErrorIs(s.intake.DecideAnswer(s.Ctx, ids[0], "again"), domain.ErrNotFound)
}

func (s *IntakeTestSuite) TestVoice_UploadRefused_TextAnswerIsPostedWithOneFailureLine() {
	const answer = "The tribute keeps one photo per day."
	s.slack.RejectUploads = "missing_scope"
	s.hearWith(s.voiceOn())
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Why only 39 photos?")))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], answer))

	posts := s.plainPosts()
	s.Require().Len(posts, 2)
	s.Equal(answer, posts[0].Text)
	s.Equal(questionTS, posts[1].ThreadTS)
	s.Contains(lower(posts[1].Text), "voice answer failed")
	s.Empty(s.slack.Uploads())
}

func (s *IntakeTestSuite) TestVoice_VoiceOff_ClipWithoutText_GetsTheVoiceOffLine() {
	s.hearWith(voice.New(voice.Commands{}))

	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Why only 39 photos?")))

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal(questionTS, posts[0].ThreadTS)
	s.Contains(lower(posts[0].Text), "voice messages are off")
	s.Empty(s.control.Typed())
	s.Empty(s.created)
}

func (s *IntakeTestSuite) TestVoice_VoiceOff_ClipWithoutTextInARunThread_GetsTheVoiceOffLine() {
	s.request(ownerMessage(runTS, "Add a health endpoint"))
	s.hearWith(voice.New(voice.Commands{}))

	s.send(voiceThreadReply("1700001000.002000", runTS, s.voiceClip("clip-1.webm", webmClip, "When is the PR ready?")))

	s.Zero(s.replies.Count())
	posts := s.plainPosts()
	s.Require().Len(posts, 1)
	s.Equal(runTS, posts[0].ThreadTS)
	s.Contains(lower(posts[0].Text), "voice messages are off")
}

func (s *IntakeTestSuite) TestVoice_SpokenFix_StopsTheTestAndStartsTheRunOnTheBugIssue() {
	s.testable("web")
	s.hearWith(s.voiceOn())
	s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[0], usecase.TestBugDecision{Summary: "Login button does nothing", Why: "the button has no click handler"}))

	s.send(voiceThreadReply("1700003000.000300", testThreadTS, s.voiceClip("clip-1.webm", webmClip, "Fix.")))

	s.Equal([]string{testThreadTS + " web"}, s.tests.Stopped())
	started := s.starter.Started()
	s.Require().Len(started, 1)
	s.Equal(domain.IssueKey("ACM-7"), started[0].Run.IssueKey)
	s.Equal(testThreadTS, started[0].Run.ThreadTS)
	s.Len(s.handedReplies(), 1)
}

func (s *IntakeTestSuite) TestVoice_SpokenRetry_RevivesTheStuckRun() {
	s.request(ownerMessage(runTS, "Add a health endpoint"))
	s.hearWith(s.voiceOn())

	s.send(voiceThreadReply("1700001000.002000", runTS, s.voiceClip("clip-1.webm", webmClip, "Retry.")))

	revived := s.starter.Revived()
	s.Require().Len(revived, 1)
	s.Equal(domain.IssueKey("ACM-7"), revived[0].Run.IssueKey)
	s.Zero(s.replies.Count())
}

func (s *IntakeTestSuite) TestVoice_SpokenRetryInCapitalsWithAnExclamation_RevivesTheStuckRun() {
	s.request(ownerMessage(runTS, "Add a health endpoint"))
	s.hearWith(s.voiceOn())

	s.send(voiceThreadReply("1700001000.002000", runTS, s.voiceClip("clip-1.webm", webmClip, "RETRY!")))

	s.Len(s.starter.Revived(), 1)
	s.Zero(s.replies.Count())
}

func (s *IntakeTestSuite) TestVoice_SpokenFixFollowedByWords_GoesToTheControlRoom() {
	s.testable("web")
	s.hearWith(s.voiceOn())
	s.onBugIssue()
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(threadReply("1700003000.000200", testThreadTS, "The login button does nothing"))
	s.Require().NoError(s.intake.FileTestBug(s.Ctx, s.handedReplies()[0], usecase.TestBugDecision{Summary: "Login button does nothing", Why: "the button has no click handler"}))

	s.send(voiceThreadReply("1700003000.000300", testThreadTS, s.voiceClip("clip-1.webm", webmClip, "Fix the login, please.")))

	s.Empty(s.starter.Started())
	s.Empty(s.tests.Stopped())
	s.Require().Len(s.handedReplies(), 2)
	typed := s.control.Typed()
	s.Contains(typed[len(typed)-2], "Fix the login, please.")
}

// voiceRun wires an intake, the asks and the run posts as serve does: one voice and one set of voice replies.
func (s *AskTestSuite) voiceRun(v *voice.Voice) (*usecase.Intake, *usecase.Status) {
	fakeBin, err := filepath.Abs(filepath.Join("testdata", "fake-agtermctl.sh"))
	s.Require().NoError(err)
	var b config.Registry
	b.Linear.Statuses = map[string]string{"implementing": "In Progress", "blocked": "Blocked"}
	product := config.Project{SlackChannel: "widgets", LinearTeam: "ACM"}
	b.Projects = []config.Project{product}
	poster := slackpost.NewPoster(s.slack.API())
	replies := usecase.NewVoiceReplies()
	s.uc = usecase.NewAsk(usecase.AskData{
		OwnerID:  askOwnerID,
		Registry: b,
		Linear:   linear.NewClient(s.linear.URL(), "k", nil),
		Slack:    poster,
		Runs:     s.runs,
		Asks:     s.asks,
		Sessions: agterm.New(fakeBin, "/tmp/ap-test.sock"),
		Waker: usecase.NewRunStarter(usecase.RunStarterData{
			Runs: s.runs, Sessions: agterm.New(fakeBin, "/tmp/ap-test.sock"), Now: s.Clock.Now,
			Inbox: usecase.NewRunInbox(usecase.RunInboxData{Runs: s.runs, Now: s.Clock.Now}),
		}),
		VoiceReplies: replies,
		Now:          s.Clock.Now,
		Sleep: func(_ context.Context, d time.Duration) error {
			s.Clock.Advance(d)
			return nil
		},
	})
	intake := usecase.NewIntake(usecase.IntakeData{
		Registry:        b,
		ChannelProducts: map[string]config.Project{askChannelID: product},
		Slack:           poster,
		Runs:            s.runs,
		Requests:        repository.NewIntakeRequest(s.DB),
		Replies:         s.uc,
		FilesDir:        s.T().TempDir(),
		Voice:           v,
		Now:             s.Clock.Now,
	})
	status := usecase.NewStatus(usecase.StatusData{
		Registry:     b,
		Slack:        poster,
		Runs:         s.runs,
		Asks:         s.asks,
		Guard:        s.uc,
		Voice:        v,
		Audio:        poster,
		VoiceReplies: replies,
		Now:          s.Clock.Now,
	})
	return intake, status
}

// voiceReply is the owner's reply in the run thread with one clip that speaks words.
func (s *AskTestSuite) voiceReply(ts, words string) controllerslack.Message {
	name := fmt.Sprintf("clip-%s.webm", ts)
	m := s.ownerReply("")
	m.TS = ts
	m.Files = []controllerslack.File{{Name: name, Mimetype: webmClip, URL: s.slack.AddFile(name, []byte(words))}}
	return m
}

func (s *AskTestSuite) TestVoice_VoiceReplyInARunThread_ReachesTheRunSessionAsItsTranscript() {
	intake, _ := s.voiceRun(s.voiceOn())

	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "When is the PR ready?")))

	lines := s.delivered()
	s.Require().Len(lines, 1)
	line := lines[0]
	s.Contains(line, "autopilot owner message on ACM-7")
	s.Contains(line, "Message (data): ")
	s.Contains(line, "When is the PR ready?")
	s.Contains(line, "voice message")
	s.Empty(s.slack.Posts())
}

func (s *AskTestSuite) TestVoice_VoiceReplyWhileAnAskIsOpen_AnswersItWithTheTranscript() {
	intake, _ := s.voiceRun(s.voiceOn())
	ask := s.open("Which database should the run use?")

	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "Use SQLite for now.")))

	stored, err := s.asks.Find(s.Ctx, ask.ID)
	s.Require().NoError(err)
	s.Equal(domain.AskAnswered, stored.Status)
	s.Equal("Use SQLite for now.", stored.Answer)
	s.Equal(domain.AnsweredBySlack, stored.AnsweredBy)
	s.Empty(s.agtermCalls("session type"))
	s.Empty(s.delivered())
}

func (s *AskTestSuite) TestVoice_VoiceReplyInARunThreadThatCannotBeTranscribed_ReachesNoSessionAndTellsTheThread() {
	intake, _ := s.voiceRun(s.voiceOf("fail.sh", "speak.sh"))

	s.Require().Error(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "When is the PR ready?")))

	s.Empty(s.agtermCalls("session type"))
	s.Empty(s.delivered())
	texts := s.threadTexts()
	s.Require().Len(texts, 1)
	s.Contains(texts[0], "model file is corrupt")
}

func (s *AskTestSuite) TestVoice_RunPostAfterAVoiceReply_IsTextAndAudioAndTheNextPostIsTextOnly() {
	intake, status := s.voiceRun(s.voiceOn())
	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "Is the PR ready?")))

	s.Require().NoError(status.Post(s.Ctx, askRunKey, "The PR is ready for review."))

	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.Equal(askChannelID, uploads[0].Channel)
	s.Equal(askThreadTS, uploads[0].ThreadTS)
	s.True(strings.HasSuffix(uploads[0].Name, ".wav"), uploads[0].Name)
	s.Contains(string(uploads[0].Content), "The PR is ready for review.")
	s.Equal(1, uploads[0].PostsBefore, "the text line comes first")

	s.Require().NoError(status.Post(s.Ctx, askRunKey, "The gate passed."))

	s.Len(s.slack.Uploads(), 1)
	s.Equal([]string{"The PR is ready for review.", "The gate passed."}, s.threadTexts())
}

func (s *AskTestSuite) TestVoice_RunPostAfterATypedReply_IsTextOnly() {
	intake, status := s.voiceRun(s.voiceOn())
	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "Is the PR ready?")))
	s.Require().NoError(status.Post(s.Ctx, askRunKey, "The PR is ready for review."))
	s.Require().Len(s.slack.Uploads(), 1)

	typed := s.ownerReply("and the tests?")
	typed.TS = "1700001600.000100"
	s.Require().NoError(intake.ThreadReply(s.Ctx, typed))
	s.Require().NoError(status.Post(s.Ctx, askRunKey, "The tests pass."))

	s.Len(s.slack.Uploads(), 1)
	s.Equal([]string{"The PR is ready for review.", "The tests pass."}, s.threadTexts())
}

func (s *AskTestSuite) TestVoice_RunPostWhoseSpeechFails_IsTextWithOneFailureLine() {
	intake, status := s.voiceRun(s.voiceOf("transcribe.sh", "fail.sh"))
	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "Is the PR ready?")))

	s.Require().NoError(status.Post(s.Ctx, askRunKey, "The PR is ready for review."))

	texts := s.threadTexts()
	s.Require().Len(texts, 2)
	s.Equal("The PR is ready for review.", texts[0])
	s.Contains(lower(texts[1]), "voice answer failed")
	s.Empty(s.slack.Uploads())
}

func TestVoiceReplies_OneMarkIsTakenByExactlyOneOfManyPosts(t *testing.T) {
	const posts = 16
	replies := usecase.NewVoiceReplies()
	replies.Mark(domain.IssueKey("ACM-7"))

	var mu sync.Mutex
	taken := 0
	var wg sync.WaitGroup
	for range posts {
		wg.Go(func() {
			if replies.Take(domain.IssueKey("ACM-7")) {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	require.Equal(t, 1, taken)
	require.False(t, replies.Take(domain.IssueKey("ACM-8")), "another run owes nothing")
}

func TestVoice_SlackManifestAsksForTheFileUploadScope(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "deploy", "slack-manifest.yaml"))
	require.NoError(t, err)
	var manifest struct {
		OAuth struct {
			Scopes struct {
				Bot []string `yaml:"bot"`
			} `yaml:"scopes"`
		} `yaml:"oauth_config"`
	}
	require.NoError(t, yaml.Unmarshal(body, &manifest))

	require.Contains(t, manifest.OAuth.Scopes.Bot, "files:write")
	require.Contains(t, manifest.OAuth.Scopes.Bot, "files:read")
}

func (s *IntakeTestSuite) TestVoice_IssueFromAVoiceMessage_PostsAndSpeaksTheAnswer() {
	const say = "Создала задачу, это займёт около 40 минут."
	s.onFileUpload("up-voice")
	s.hearWith(s.voiceOn())
	s.send(fileMessage("1700000100.000100", "", s.voiceClip("clip-1.webm", webmClip, "Add a health endpoint")))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.decideIssue(ids[0], usecase.IssueDecision{Title: "Add a health endpoint", Say: say}))

	s.Require().Len(s.created, 1)
	s.Contains(strings.Join(postTexts(s.plainPosts()), "\n"), say+"\nhttps://")
	s.Eventually(func() bool {
		up := s.slack.Uploads()
		return len(up) == 1 && strings.HasSuffix(string(up[0].Content), say)
	}, 5*time.Second, 20*time.Millisecond, "the answer is spoken: %v", s.slack.Uploads())
}

func (s *IntakeTestSuite) TestIntake_IssueFromATypedMessage_PostsTheAnswerAsTextOnly() {
	const say = "Created the issue; it takes about 30 minutes."
	s.hearWith(s.voiceOn())
	s.send(ownerMessage("1700000100.000100", "Add a health endpoint"))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)

	s.Require().NoError(s.decideIssue(ids[0], usecase.IssueDecision{Title: "Add a health endpoint", Say: say}))

	s.Contains(strings.Join(postTexts(s.plainPosts()), "\n"), say+"\nhttps://")
	// the condition may still run after Never returns, while the next test's SetupTest replaces s.slack
	slack := s.slack
	s.Never(func() bool { return len(slack.Uploads()) > 0 }, 300*time.Millisecond, 20*time.Millisecond)
}

func postTexts(posts []SlackPost) []string {
	out := make([]string, 0, len(posts))
	for _, p := range posts {
		out = append(out, p.Text)
	}
	return out
}
