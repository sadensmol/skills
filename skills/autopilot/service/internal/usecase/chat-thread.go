package usecase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	telegramVoiceName = "answer.ogg"
	// convertStderrLimit bounds the converter output that a failure line quotes.
	convertStderrLimit = 300
)

var errTelegramOff = errors.New("telegram is off: nothing goes to or comes from a telegram chat")

// ITelegramChat sends texts and voice notes to a Telegram chat as replies to its messages, and reads its files.
type ITelegramChat interface {
	Send(ctx context.Context, chat domain.TelegramChat, replyTo int64, text string) error
	SendVoice(ctx context.Context, chat domain.TelegramChat, replyTo int64, ogg []byte) error
	Download(ctx context.Context, fileID string) ([]byte, error)
}

// ChatSlack is the Slack poster with Thread, Download and Audio routed by channel: a Telegram channel id gets its
// line and its voice note in that chat, and a Telegram file reference is read from Telegram.
type ChatSlack struct {
	ISlack
	Telegram ITelegramChat
	// ConvertAudio turns the spoken WAV answer into Ogg/Opus for Telegram, without a shell.
	ConvertAudio []string
}

// Download reads a Telegram file by its reference, or any other file through the wrapped poster.
func (c ChatSlack) Download(ctx context.Context, url string) ([]byte, error) {
	fileID, ok := domain.TelegramFileOf(url)
	if !ok {
		return c.ISlack.Download(ctx, url)
	}
	if c.Telegram == nil {
		return nil, errTelegramOff
	}
	return c.Telegram.Download(ctx, fileID)
}

// Audio sends a spoken WAV answer as a voice note to a Telegram chat, converted to Ogg/Opus, as a reply to the
// message threadTS; any other channel gets it through the wrapped poster.
func (c ChatSlack) Audio(ctx context.Context, channelID, threadTS, name string, content []byte) error {
	chat, ok := domain.TelegramChatOf(channelID)
	if !ok {
		return c.ISlack.Audio(ctx, channelID, threadTS, name, content)
	}
	if c.Telegram == nil {
		return errTelegramOff
	}
	replyTo, err := strconv.ParseInt(threadTS, 10, 64)
	if err != nil {
		return fmt.Errorf("telegram message id %q is not a number: %w", threadTS, err)
	}
	ogg, err := c.convert(ctx, content)
	if err != nil {
		return err
	}
	return c.Telegram.SendVoice(ctx, chat, replyTo, ogg)
}

// convert runs telegram.convert_audio, without a shell, on a WAV file and reads the Ogg/Opus file it writes.
func (c ChatSlack) convert(ctx context.Context, wav []byte) ([]byte, error) {
	if len(c.ConvertAudio) == 0 {
		return nil, errors.New("cannot convert the voice answer: telegram.convert_audio is not set")
	}
	dir, err := os.MkdirTemp("", "autopilot-voice-*")
	if err != nil {
		return nil, fmt.Errorf("cannot make a folder for the voice answer: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot remove the voice answer folder %s", dir)
		}
	}()
	in, out := filepath.Join(dir, "answer.wav"), filepath.Join(dir, telegramVoiceName)
	if err := os.WriteFile(in, wav, 0o600); err != nil {
		return nil, fmt.Errorf("cannot write the voice answer: %w", err)
	}
	args := make([]string, 0, len(c.ConvertAudio))
	for _, a := range c.ConvertAudio {
		args = append(args, strings.NewReplacer("{in}", in, "{out}", out).Replace(a))
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > convertStderrLimit {
			detail = detail[:convertStderrLimit]
		}
		return nil, fmt.Errorf("cannot convert the voice answer to Ogg/Opus (%s): %w", detail, err)
	}
	ogg, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("cannot read the converted voice answer: %w", err)
	}
	return ogg, nil
}

// Thread posts text in the thread of a Slack message, or replies to the message threadTS of a Telegram chat.
func (c ChatSlack) Thread(ctx context.Context, channelID, threadTS, text string) error {
	chat, ok := domain.TelegramChatOf(channelID)
	if !ok {
		return c.ISlack.Thread(ctx, channelID, threadTS, text)
	}
	if c.Telegram == nil {
		return errTelegramOff
	}
	replyTo, err := strconv.ParseInt(threadTS, 10, 64)
	if err != nil {
		return fmt.Errorf("telegram message id %q is not a number: %w", threadTS, err)
	}
	return c.Telegram.Send(ctx, chat, replyTo, text)
}
