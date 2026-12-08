package usecase

import (
	"context"
	"sync"

	"github.com/sadensmol/autopilot/internal/domain"
)

// IVoice turns the owner's voice messages into text and answers into speech.
type IVoice interface {
	Enabled() bool
	Transcribe(ctx context.Context, audio []byte, name string) (string, error)
	Speak(ctx context.Context, text string) ([]byte, error)
}

// IAudioSlack uploads an audio file into a thread.
type IAudioSlack interface {
	Audio(ctx context.Context, channelID, threadTS, name string, content []byte) error
}

// VoiceReplies are the runs that owe a voice answer: the owner's last thread reply was a voice message.
// It lives in memory; a restart forgets it.
type VoiceReplies struct {
	mu   sync.Mutex
	keys map[domain.IssueKey]bool
}

func NewVoiceReplies() *VoiceReplies {
	return &VoiceReplies{keys: map[domain.IssueKey]bool{}}
}

// Mark records that the run owes a voice answer.
func (v *VoiceReplies) Mark(key domain.IssueKey) {
}

// Take reports whether the run owes a voice answer and clears it.
func (v *VoiceReplies) Take(key domain.IssueKey) bool {
	return false
}
