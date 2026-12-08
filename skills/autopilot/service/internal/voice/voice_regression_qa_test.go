package voice_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/voice"
)

func TestSpeak_CommandThatWritesNoFile_IsAnError(t *testing.T) {
	v := voice.New(voice.Commands{Transcribe: script(t, "{in}", "echo hi\n"), Speak: script(t, "{out}", "exit 0\n")})

	audio, err := v.Speak(context.Background(), "The PR is ready.")

	require.Error(t, err)
	assert.Empty(t, audio)
}

func TestTranscribe_FailingCommandWithoutStderr_IsAnErrorButNotNoSpeech(t *testing.T) {
	v := voice.New(voice.Commands{Transcribe: script(t, "{in}", "exit 4\n"), Speak: script(t, "{out}", "exit 0\n")})

	text, err := v.Transcribe(context.Background(), []byte("words"), "audio_message.webm")

	require.Error(t, err)
	assert.NotErrorIs(t, err, voice.ErrNoSpeech)
	assert.Empty(t, text)
}

func TestTranscribe_PlaceholderInsideAnArgument_IsReplaced(t *testing.T) {
	v := voice.New(voice.Commands{
		Transcribe: script(t, "--file={in}", "IFS= read -r w < \"${1#--file=}\" || [ -n \"$w\" ]\nprintf '%s\\n' \"$w\"\n"),
		Speak:      script(t, "{out}", "exit 0\n"),
	})

	text, err := v.Transcribe(context.Background(), []byte("Add a health endpoint"), "clip.m4a")

	require.NoError(t, err)
	assert.Equal(t, "Add a health endpoint", text)
}

func TestTranscribe_LongStderr_ErrorKeepsOnlyItsLastLines(t *testing.T) {
	body := "for n in 1 2 3 4 5 6 7 8; do echo \"trace line $n\" >&2; done\necho 'model file is corrupt' >&2\nexit 1\n"
	v := voice.New(voice.Commands{Transcribe: script(t, "{in}", body), Speak: script(t, "{out}", "exit 0\n")})

	_, err := v.Transcribe(context.Background(), []byte("words"), "audio_message.webm")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "model file is corrupt")
	assert.NotContains(t, err.Error(), "trace line 1")
}
