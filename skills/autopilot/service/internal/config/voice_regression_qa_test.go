package config_test

import (
	"slices"
	"testing"

	"github.com/sadensmol/autopilot/internal/config"
)

func TestLoadSettings_CompleteVoiceSettingsLoad(t *testing.T) {
	dir := newDir(t, validConfig+"voice:\n"+transcribeOK+speakOK, validSecrets, 0o700, 0o600)

	s, err := config.LoadSettings(dir)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(s.Voice.Transcribe, []string{"sh", "transcribe.py", "{in}"}) || !slices.Equal(s.Voice.Speak, []string{"sh", "speak.py", "{out}"}) {
		t.Fatalf("voice = %+v", s.Voice)
	}
}

func TestLoadSettings_NoVoiceSettings_LoadWithVoiceOff(t *testing.T) {
	s, err := config.LoadSettings(newDir(t, validConfig, validSecrets, 0o700, 0o600))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(s.Voice.Transcribe) != 0 || len(s.Voice.Speak) != 0 {
		t.Fatalf("voice = %+v", s.Voice)
	}
}
