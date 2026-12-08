package voice_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/voice"
)

// script writes a shell script and returns the command that runs it with /bin/sh and the placeholder arg.
func script(t *testing.T, placeholder, body string) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cmd.sh")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return []string{"/bin/sh", path, placeholder}
}

// seenFile is where a script writes the path it got for the placeholder.
func seenFile(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "seen")
}

func readSeen(t *testing.T, path string) string {
	t.Helper()
	seen, err := os.ReadFile(path)
	require.NoError(t, err, "the command did not run")
	return string(seen)
}

func TestTranscribe_PrintsTheTrimmedTextOfATempFileWithTheClipExtension_AndRemovesIt(t *testing.T) {
	seen := seenFile(t)
	transcribe := script(t, "{in}", fmt.Sprintf("printf '%%s' \"$1\" > %q\nIFS= read -r words < \"$1\" || [ -n \"$words\" ]\nprintf '  %%s  \\n\\n' \"$words\"\n", seen))
	v := voice.New(voice.Commands{Transcribe: transcribe, Speak: script(t, "{out}", "exit 0\n")})

	text, err := v.Transcribe(context.Background(), []byte("Add a health endpoint"), "audio_message.webm")

	require.NoError(t, err)
	assert.Equal(t, "Add a health endpoint", text)
	path := readSeen(t, seen)
	assert.True(t, strings.HasSuffix(path, ".webm"), path)
	assert.NoFileExists(t, path)
}

func TestTranscribe_BlankOutput_IsErrNoSpeech(t *testing.T) {
	v := voice.New(voice.Commands{Transcribe: script(t, "{in}", "printf ' \\n\\n'\n"), Speak: script(t, "{out}", "exit 0\n")})

	_, err := v.Transcribe(context.Background(), []byte("silence"), "audio_message.webm")

	require.ErrorIs(t, err, voice.ErrNoSpeech)
}

func TestTranscribe_FailingCommand_ErrorCarriesItsStderr(t *testing.T) {
	v := voice.New(voice.Commands{
		Transcribe: script(t, "{in}", "echo 'loading the model' >&2\necho 'model file is corrupt' >&2\nexit 3\n"),
		Speak:      script(t, "{out}", "exit 0\n"),
	})

	_, err := v.Transcribe(context.Background(), []byte("words"), "audio_message.webm")

	require.Error(t, err)
	assert.NotErrorIs(t, err, voice.ErrNoSpeech)
	assert.Contains(t, err.Error(), "model file is corrupt")
}

func TestTranscribe_EndedContext_StopsACommandThatHangsWithAChildProcess(t *testing.T) {
	v := voice.New(voice.Commands{Transcribe: script(t, "{in}", "sleep 30\necho late\n"), Speak: script(t, "{out}", "exit 0\n")})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()

	_, err := v.Transcribe(ctx, []byte("words"), "audio_message.webm")

	require.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second, "the command outlived its context")
}

func TestSpeak_SendsTheTextOnStdinAndReturnsTheFileOfOut_AndRemovesIt(t *testing.T) {
	const text = "The PR is ready for review."
	seen := seenFile(t)
	speak := script(t, "{out}", fmt.Sprintf("printf '%%s' \"$1\" > %q\nprintf 'RIFF' > \"$1\"\ncat >> \"$1\"\n", seen))
	v := voice.New(voice.Commands{Transcribe: script(t, "{in}", "echo hi\n"), Speak: speak})

	audio, err := v.Speak(context.Background(), text)

	require.NoError(t, err)
	assert.Equal(t, "RIFF"+text, string(audio))
	path := readSeen(t, seen)
	assert.NotEmpty(t, path)
	assert.NoFileExists(t, path)
}

func TestSpeak_TextIsNeverRunAsAShellCommand(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	text := fmt.Sprintf("hi $(touch %s) `touch %s`; touch %s", first, second, second)
	v := voice.New(voice.Commands{Transcribe: script(t, "{in}", "echo hi\n"), Speak: script(t, "{out}", "cat > \"$1\"\n")})

	audio, err := v.Speak(context.Background(), text)

	require.NoError(t, err)
	assert.Equal(t, text, string(audio))
	assert.NoFileExists(t, first)
	assert.NoFileExists(t, second)
}

func TestSpeak_FailingCommand_ErrorCarriesItsStderr(t *testing.T) {
	v := voice.New(voice.Commands{
		Transcribe: script(t, "{in}", "echo hi\n"),
		Speak:      script(t, "{out}", "echo 'voice en_US is missing' >&2\nexit 1\n"),
	})

	audio, err := v.Speak(context.Background(), "The PR is ready.")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "voice en_US is missing")
	assert.Empty(t, audio)
}
