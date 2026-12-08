package usecase

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/voice"
)

const (
	voiceOffText = "Voice messages are off, so nothing was done: set voice in config.yaml to turn them on, or write the message."
	noSpeechText = "No speech found in the voice message, so nothing was done."
	// voiceNote goes before the owner's words in a hand-over line of a voice message.
	voiceNote  = "It is a voice message: the message is its transcript, and the answer is also spoken, so keep it short. "
	answerName = "answer.wav"
	// voiceAnswerTimeout bounds the speech (at most 2 minutes in the voice package), the upload and the failure line.
	voiceAnswerTimeout = 3 * time.Minute
	// commandPunctuation is what a transcript adds around a spoken one-word command.
	commandPunctuation = ".!?, "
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
	v.mu.Lock()
	defer v.mu.Unlock()
	v.keys[key] = true
}

// Take reports whether the run owes a voice answer and clears it.
func (v *VoiceReplies) Take(key domain.IssueKey) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	owed := v.keys[key]
	delete(v.keys, key)
	return owed
}

// voiceAnswer speaks a text answer that is posted already and uploads the speech into its thread.
type voiceAnswer struct {
	voice IVoice
	slack IStatusSlack
	audio IAudioSlack
}

// post never returns an error: the text answer is in the thread, so a failure is one line there and a log line.
// It runs on its own time limit, not the caller's: a CLI that closes its connection while the answer is spoken must
// not lose the speech or the failure line.
func (a voiceAnswer) post(ctx context.Context, channelID, threadTS, text string) {
	if a.voice == nil || a.audio == nil || !a.voice.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), voiceAnswerTimeout)
	defer cancel()
	audio, err := a.voice.Speak(ctx, text)
	if err == nil {
		err = a.audio.Audio(ctx, channelID, threadTS, answerName, audio)
	}
	if err == nil {
		return
	}
	log.Ctx(ctx).Warn().Err(err).Msgf("cannot post the voice answer in thread %s of %s", threadTS, channelID)
	if err := a.slack.Thread(ctx, channelID, threadTS, fmt.Sprintf("Voice answer failed: %s", err)); err != nil {
		log.Ctx(ctx).Error().Err(err).Msgf("cannot tell thread %s of %s that the voice answer failed", threadTS, channelID)
	}
}

// hear turns the audio files of an owner message into text: the transcript follows any typed text, and the message
// is marked as voice. A message without audio comes back as it is, and so does one with typed text while voice is
// off. It reports false when the message must go no further, after it told the owner in the thread why.
func (i *Intake) hear(ctx context.Context, m controllerslack.Message) (controllerslack.Message, bool, error) {
	clips := slices.DeleteFunc(slices.Clone(m.Files), func(f controllerslack.File) bool {
		return !strings.HasPrefix(f.Mimetype, "audio/")
	})
	if len(clips) == 0 {
		return m, true, nil
	}
	thread := controllerslack.Message{ChannelID: m.ChannelID, TS: cmp.Or(m.ThreadTS, m.TS)}
	typed := strings.TrimSpace(m.Text)
	if i.d.Voice == nil || !i.d.Voice.Enabled() {
		if strings.TrimSpace(plainText(typed)) != "" {
			return m, true, nil
		}
		i.tell(ctx, thread, voiceOffText)
		return m, false, nil
	}
	var texts []string
	if typed != "" {
		texts = append(texts, typed)
	}
	for _, clip := range clips {
		audio, err := i.d.Slack.Download(ctx, clip.URL)
		if err != nil {
			i.tell(ctx, thread, fmt.Sprintf("Could not download the voice message %s, so nothing was done.", clip.Name))
			return m, false, fmt.Errorf("cannot download voice message %s of %s: %w", clip.Name, m.TS, err)
		}
		text, err := i.d.Voice.Transcribe(ctx, audio, clip.Name)
		if errors.Is(err, voice.ErrNoSpeech) {
			i.tell(ctx, thread, noSpeechText)
			return m, false, nil
		}
		if err != nil {
			i.tell(ctx, thread, fmt.Sprintf("Could not transcribe the voice message, so nothing was done: %s", err))
			return m, false, fmt.Errorf("cannot transcribe voice message %s of %s: %w", clip.Name, m.TS, err)
		}
		texts = append(texts, text)
	}
	m.Text = strings.Join(texts, "\n")
	m.Voice = true
	return m, true, nil
}

// spokenNote is the voice note of a hand-over line, empty for a typed message.
func spokenNote(m controllerslack.Message) string {
	if m.Voice {
		return voiceNote
	}
	return ""
}

// replyWord is the plain text of a reply as a command word; a transcript loses the punctuation speech adds.
func replyWord(m controllerslack.Message) string {
	word := strings.TrimSpace(plainText(m.Text))
	if m.Voice {
		word = strings.Trim(word, commandPunctuation)
	}
	return word
}
