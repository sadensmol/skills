package tests

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/voice"
)

const (
	callerTimeout = 200 * time.Millisecond
	slowSpeak     = "/bin/sleep 1\n/bin/cat > \"$1\"\n"
	slowFail      = "/bin/sleep 1\necho 'voice is missing' >&2\nexit 1\n"
)

// slowVoice transcribes with the fake command and speaks with a script that takes a second.
func (s *IntakeTestSuite) slowVoice(speak string) *voice.Voice {
	path := filepath.Join(s.T().TempDir(), "slow-speak.sh")
	s.Require().NoError(os.WriteFile(path, []byte(speak), 0o600))
	return voice.New(voice.Commands{
		Transcribe: []string{"/bin/sh", s.voiceScript("transcribe.sh"), "{in}"},
		Speak:      []string{"/bin/sh", path, "{out}"},
	})
}

func (s *IntakeTestSuite) answerWithShortCaller(v *voice.Voice, answer string) {
	s.hearWith(v)
	s.send(fileMessage(questionTS, "", s.voiceClip("clip-1.webm", webmClip, "Why only 39 photos?")))
	ids := s.handedRequests()
	s.Require().Len(ids, 1)
	ctx, cancel := context.WithTimeout(s.Ctx, callerTimeout)
	defer cancel()

	s.Require().NoError(s.intake.DecideAnswer(ctx, ids[0], answer))
}

func (s *IntakeTestSuite) TestVoiceAnswer_CallerContextEndsDuringSpeech_TheAudioIsStillUploaded() {
	const answer = "The tribute keeps one photo per day."

	s.answerWithShortCaller(s.slowVoice(slowSpeak), answer)

	uploads := s.slack.Uploads()
	s.Require().Len(uploads, 1)
	s.Equal(answer, string(uploads[0].Content))
}

func (s *IntakeTestSuite) TestVoiceAnswer_CallerContextEndsDuringFailingSpeech_TheFailureLineIsStillPosted() {
	s.answerWithShortCaller(s.slowVoice(slowFail), "The tribute keeps one photo per day.")

	posts := s.plainPosts()
	s.Require().Len(posts, 2)
	s.True(strings.Contains(strings.ToLower(posts[1].Text), "voice answer failed"), posts[1].Text)
	s.Contains(posts[1].Text, "voice is missing")
	s.Empty(s.slack.Uploads())
}
