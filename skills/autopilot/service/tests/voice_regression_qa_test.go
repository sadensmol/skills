package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/slack-go/slack"

	controllertelegram "github.com/sadensmol/autopilot/internal/controller/telegram"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/voice"
)

func (s *IntakeTestSuite) TestVoice_VoiceOff_TypedTextWithAClip_IsHandedOverAsToday() {
	s.hearWith(voice.New(voice.Commands{}))

	s.send(fileMessage(questionTS, "why does this recording crackle?", s.voiceClip("clip-1.webm", webmClip, "Hello there")))

	typed := s.control.Typed()
	s.Require().Len(typed, 2)
	s.True(strings.Contains(typed[0], "Message (data): why does this recording crackle?"), typed[0])
	s.NotContains(typed[0], "Hello there")
	s.NotContains(typed[0], "voice message")
	ids := s.handedRequests()
	s.Require().Len(ids, 1)
	s.Contains(typed[0], "attached files: "+filepath.Join(s.filesDir, "request-"+strconv.FormatInt(ids[0], 10), "1-clip-1.webm"))
	s.Empty(s.plainPosts())
}

func (s *IntakeTestSuite) TestVoice_ClipSlackWillNotServe_GetsOneLineAndNothingElse() {
	s.hearWith(s.voiceOn())
	// without the files:read scope slack answers a file link with its login page
	link := s.slack.AddFile("clip-1.webm", []byte("<!DOCTYPE html><html><body>sign in</body></html>"))

	s.send(fileMessage(questionTS, "", slack.File{Name: "clip-1.webm", Mimetype: webmClip, URLPrivateDownload: link}))

	posts := s.slack.Posts()
	s.Require().Len(posts, 1)
	s.Equal(questionTS, posts[0].ThreadTS)
	s.Contains(posts[0].Text, "clip-1.webm")
	s.Empty(s.control.Typed())
	s.Empty(s.created)
}

func (s *IntakeTestSuite) TestVoice_TypedQuestionWithVoiceOn_GetsATextOnlyAnswer() {
	s.hearWith(s.voiceOn())
	s.send(ownerMessage(questionTS, "why does the tribute show only 39 photos?"))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)
	s.NotContains(s.control.Typed()[0], "voice message")

	s.Require().NoError(s.intake.DecideAnswer(s.Ctx, ids[0], "The tribute keeps one photo per day."))

	s.Len(s.plainPosts(), 1)
	s.Empty(s.slack.Uploads())
}

// heldSpeech is a speak command that starts, then waits until the test releases it; it fails when failing is set.
type heldSpeech struct {
	started, release string
	voice            *voice.Voice
}

func (s *Suite) holdSpeech(failing bool) *heldSpeech {
	dir := s.T().TempDir()
	h := &heldSpeech{started: filepath.Join(dir, "started"), release: filepath.Join(dir, "release")}
	finish := "/bin/cat > \"$1\"\n"
	if failing {
		finish = "echo 'voice is missing' >&2\nexit 1\n"
	}
	body := fmt.Sprintf(": > %q\nwhile [ ! -f %q ]; do /bin/sleep 0.02; done\n%s", h.started, h.release, finish)
	speak := filepath.Join(dir, "held-speak.sh")
	s.Require().NoError(os.WriteFile(speak, []byte(body), 0o600))
	h.voice = voice.New(voice.Commands{
		Transcribe: []string{"/bin/sh", s.voiceScript("transcribe.sh"), "{in}"},
		Speak:      []string{"/bin/sh", speak, "{out}"},
	})
	// a failed test must not leave the speech waiting
	t := s.T()
	t.Cleanup(func() {
		if err := h.free(); err != nil {
			t.Error(err)
		}
	})
	return h
}

func (h *heldSpeech) free() error {
	return os.WriteFile(h.release, nil, 0o600)
}

func (s *Suite) waitSpeaking(h *heldSpeech) {
	s.Require().Eventually(func() bool {
		_, err := os.Stat(h.started)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "the speech never started")
}

func (s *Suite) waitDone(done <-chan error) {
	select {
	case err := <-done:
		s.Require().NoError(err)
	case <-time.After(10 * time.Second):
		s.Fail("the answer call did not return")
	}
}

func (s *IntakeTestSuite) TestVoice_AnotherMessageIsHandedOverWhileAnAnswerIsSpoken() {
	held := s.holdSpeech(false)
	s.hearWith(held.voice)
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Why only 39 photos?")))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)
	done := make(chan error, 1)
	go func() { done <- s.intake.DecideAnswer(s.Ctx, ids[0], "The tribute keeps one photo per day.") }()
	s.waitSpeaking(held)

	sent := make(chan struct{})
	go func() {
		defer close(sent)
		s.send(ownerMessage("1700005000.000100", "and what about the videos?"))
	}()

	s.Require().Eventually(func() bool { return len(s.handedRequests()) == 2 }, 5*time.Second, 10*time.Millisecond,
		"a new message waited for the speech of another answer")
	s.Empty(s.slack.Uploads())
	s.Require().NoError(held.free())
	s.waitDone(done)
	<-sent
	s.Len(s.slack.Uploads(), 1)
}

func (s *IntakeTestSuite) TestVoice_AnotherTestReplyIsHandedOverWhileATestAnswerIsSpoken() {
	held := s.holdSpeech(false)
	s.testable("web")
	s.hearWith(held.voice)
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(voiceThreadReply("1700003000.000200", testThreadTS, s.voiceClip("clip-1.webm", webmClip, "What does the red banner mean?")))
	ids := s.handedReplies()
	s.Require().Len(ids, 1)
	done := make(chan error, 1)
	go func() { done <- s.intake.AnswerTestReply(s.Ctx, ids[0], "It means the build failed.") }()
	s.waitSpeaking(held)

	sent := make(chan struct{})
	go func() {
		defer close(sent)
		s.send(threadReply("1700003000.000300", testThreadTS, "The footer overlaps the form"))
	}()

	s.Require().Eventually(func() bool { return len(s.handedReplies()) == 2 }, 5*time.Second, 10*time.Millisecond,
		"a test reply waited for the speech of another answer")
	s.Require().NoError(held.free())
	s.waitDone(done)
	<-sent
	s.Len(s.slack.Uploads(), 1)
}

func (s *IntakeTestSuite) TestVoice_TestAnswerCallerGoneDuringFailingSpeech_TheFailureLineIsStillPosted() {
	held := s.holdSpeech(true)
	s.testable("web")
	s.hearWith(held.voice)
	s.send(ownerMessage(testThreadTS, "test"))
	s.send(voiceThreadReply("1700003000.000200", testThreadTS, s.voiceClip("clip-1.webm", webmClip, "What does the red banner mean?")))
	ids := s.handedReplies()
	s.Require().Len(ids, 1)
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- s.intake.AnswerTestReply(ctx, ids[0], "It means the build failed.") }()
	s.waitSpeaking(held)

	cancel()
	s.Require().NoError(held.free())

	s.waitDone(done)
	posts := s.plainPosts()
	s.Require().NotEmpty(posts)
	last := posts[len(posts)-1]
	s.Equal(testThreadTS, last.ThreadTS)
	s.Contains(lower(last.Text), "voice answer failed")
	s.Contains(last.Text, "voice is missing")
	s.Empty(s.slack.Uploads())
}

func (s *AskTestSuite) TestVoice_RunPostCallerGoneDuringSpeech_TheAudioIsStillUploaded() {
	held := s.holdSpeech(false)
	intake, status := s.voiceRun(held.voice)
	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "Is the PR ready?")))
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- status.Post(ctx, askRunKey, "The PR is ready for review.") }()
	s.waitSpeaking(held)

	cancel()
	s.Require().NoError(held.free())

	s.waitDone(done)
	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.Equal(askThreadTS, uploads[0].ThreadTS)
	s.Equal("The PR is ready for review.", string(uploads[0].Content))
	s.Equal([]string{"The PR is ready for review."}, s.threadTexts())
}

func (s *AskTestSuite) TestVoice_RunPostCallerGoneDuringFailingSpeech_TheFailureLineIsStillPosted() {
	held := s.holdSpeech(true)
	intake, status := s.voiceRun(held.voice)
	s.Require().NoError(intake.ThreadReply(s.Ctx, s.voiceReply("1700001500.000100", "Is the PR ready?")))
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() { done <- status.Post(ctx, askRunKey, "The PR is ready for review.") }()
	s.waitSpeaking(held)

	cancel()
	s.Require().NoError(held.free())

	s.waitDone(done)
	texts := s.threadTexts()
	s.Require().Len(texts, 2)
	s.Contains(lower(texts[1]), "voice answer failed")
	s.Contains(texts[1], "voice is missing")
	s.Empty(s.slack.Uploads())
}

// a stop during the transcription of a Telegram voice note left its row claimed, so the note was lost without a word
func (s *TelegramTestSuite) TestVoice_StopDuringTheTranscriptionOfAVoiceNote_TheNextStartAsksForItAgainOnce() {
	started := filepath.Join(s.T().TempDir(), "started")
	script := filepath.Join(s.T().TempDir(), "slow-transcribe.sh")
	s.Require().NoError(os.WriteFile(script, []byte(fmt.Sprintf("printf started > %q\n/bin/sleep 10\n", started)), 0o600))
	s.withVoice(voice.New(voice.Commands{
		Transcribe: []string{"/bin/sh", script, "{in}"},
		Speak:      []string{"/bin/sh", s.voiceScript("speak.sh"), "{out}"},
	}), s.toOgg())
	s.tg.AddFile(tgVoiceFile, tgVoicePath, []byte("add a dark mode"))
	ctx, stop := context.WithCancel(s.Ctx)
	done := make(chan error, 1)
	go func() {
		done <- s.intake.TelegramRequest(ctx, controllertelegram.Message{
			Chat: domain.TelegramChat(tgWidgetsChat), ID: tgMessageID, UserID: tgOwner, VoiceFileID: tgVoiceFile, VoiceMimeType: "audio/ogg",
		})
	}()
	s.Eventually(func() bool { _, err := os.Stat(started); return err == nil }, tgWait, 10*time.Millisecond, "the transcription never started")

	stop()
	select {
	case <-done:
	case <-time.After(tgWait):
		s.FailNow("the voice note work did not end after the stop")
	}
	s.Clock.Advance(5 * time.Minute)
	s.build()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))

	sent := s.tg.Sent()
	s.Require().Len(sent, 1, "the owner is asked once to send the voice note again")
	s.Equal(tgMessageID, sent[0].ReplyTo)
	s.Contains(sent[0].Text, tgSendAgain)
	s.Empty(s.requestLines())
	s.build()
	s.Require().NoError(s.intake.RecoverRequests(s.Ctx))
	s.Len(s.tg.Sent(), 1, "a second restart asks no more")
}
