// Package voice runs the speech commands of the settings: one turns an audio file into text, one turns a text into
// an audio file. The commands run without a shell, so no text of the owner can start another command.
package voice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	InPlaceholder  = "{in}"
	OutPlaceholder = "{out}"
	// LanguageEnv tells the speak command the language of the text: en or ru.
	LanguageEnv = "AUTOPILOT_VOICE_LANGUAGE"

	transcribeTimeout = 10 * time.Minute
	speakTimeout      = 2 * time.Minute
	// stderrLines is how much of the stderr of a failed command its error carries.
	stderrLines = 5
	answerFile  = "answer.wav"
)

// ErrNoSpeech is the error of a transcription that found no words.
var ErrNoSpeech = errors.New("no speech in the audio")

// Commands are the speech commands of the settings: Transcribe holds {in}, Speak holds {out}.
type Commands struct {
	Transcribe []string
	Speak      []string
}

// Voice runs the speech commands.
type Voice struct {
	c Commands
}

func New(c Commands) *Voice {
	return &Voice{c: c}
}

// Enabled is true when both commands are set.
func (v *Voice) Enabled() bool {
	return len(v.c.Transcribe) > 0 && len(v.c.Speak) > 0
}

// Transcribe returns the text of an audio file; name gives the file extension, which tells the command the format.
func (v *Voice) Transcribe(ctx context.Context, audio []byte, name string) (string, error) {
	dir, err := os.MkdirTemp("", "autopilot-voice-")
	if err != nil {
		return "", fmt.Errorf("cannot make a folder for the audio: %w", err)
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "clip"+filepath.Ext(name))
	if err := os.WriteFile(in, audio, 0o600); err != nil {
		return "", fmt.Errorf("cannot write the audio: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, transcribeTimeout)
	defer cancel()
	out, err := run(ctx, withPath(v.c.Transcribe, InPlaceholder, in), "", nil)
	if err != nil {
		return "", fmt.Errorf("cannot transcribe: %w", err)
	}
	text := strings.TrimSpace(out)
	if text == "" {
		return "", ErrNoSpeech
	}
	return text, nil
}

// Speak returns the speech of a text as a WAV file; the text goes to the command on stdin, and its language in
// LanguageEnv.
func (v *Voice) Speak(ctx context.Context, text string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "autopilot-voice-")
	if err != nil {
		return nil, fmt.Errorf("cannot make a folder for the speech: %w", err)
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, answerFile)
	ctx, cancel := context.WithTimeout(ctx, speakTimeout)
	defer cancel()
	env := append(os.Environ(), fmt.Sprintf("%s=%s", LanguageEnv, domain.DetectLanguage(text)))
	if _, err := run(ctx, withPath(v.c.Speak, OutPlaceholder, out), text, env); err != nil {
		return nil, fmt.Errorf("cannot speak: %w", err)
	}
	audio, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("cannot read the speech: %w", err)
	}
	return audio, nil
}

// withPath is the command with every placeholder replaced by path.
func withPath(command []string, placeholder, path string) []string {
	args := make([]string, len(command))
	for n, arg := range command {
		args[n] = strings.ReplaceAll(arg, placeholder, path)
	}
	return args
}

// run runs the command in its own process group, so the end of ctx stops it and every child it started, and
// returns its stdout. A nil env is the environment of the service. A failure carries the last lines of its stderr.
func run(ctx context.Context, args []string, stdin string, env []string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = env
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// a child that outlives the kill must not hold the process open
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if tail := lastLines(stderr.String()); tail != "" {
			return "", fmt.Errorf("%s: %w", tail, err)
		}
		return "", err
	}
	return stdout.String(), nil
}

func lastLines(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > stderrLines {
		lines = lines[len(lines)-stderrLines:]
	}
	return strings.TrimSpace(strings.Join(lines, "; "))
}
