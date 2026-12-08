package voice

import (
	"context"
	"errors"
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
	return false
}

// Transcribe returns the text of an audio file; name gives the file extension.
func (v *Voice) Transcribe(ctx context.Context, audio []byte, name string) (string, error) {
	return "", nil
}

// Speak returns the audio of a text as a WAV file.
func (v *Voice) Speak(ctx context.Context, text string) ([]byte, error) {
	return nil, nil
}
