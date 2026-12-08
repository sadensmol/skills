package tests

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/slack-go/slack"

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
