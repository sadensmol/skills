package config_test

import (
	"strings"
	"testing"

	"github.com/sadensmol/autopilot/internal/config"
)

const (
	transcribeOK = "  transcribe: [sh, transcribe.py, \"{in}\"]\n"
	speakOK      = "  speak: [sh, speak.py, \"{out}\"]\n"
)

func TestLoadSettings_IncompleteVoiceSettingsStopTheStart(t *testing.T) {
	tests := map[string]struct {
		voice, wantErr string
	}{
		"only_transcribe":            {voice: transcribeOK, wantErr: "key voice"},
		"only_speak":                 {voice: speakOK, wantErr: "key voice"},
		"transcribe_without_in":      {voice: "  transcribe: [sh, transcribe.py, clip.webm]\n" + speakOK, wantErr: "voice.transcribe"},
		"speak_without_out":          {voice: transcribeOK + "  speak: [sh, speak.py, answer.wav]\n", wantErr: "voice.speak"},
		"unknown_transcribe_program": {voice: "  transcribe: [no-such-speech-program-qa, \"{in}\"]\n" + speakOK, wantErr: "voice.transcribe"},
		"unknown_speak_program":      {voice: transcribeOK + "  speak: [no-such-speech-program-qa, \"{out}\"]\n", wantErr: "voice.speak"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := newDir(t, validConfig+"voice:\n"+tc.voice, validSecrets, 0o700, 0o600)

			_, err := config.LoadSettings(dir)

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to name %q", err, tc.wantErr)
			}
		})
	}
}
