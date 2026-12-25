package usecase

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/sadensmol/autopilot/internal/domain"
)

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
	return c.ISlack.Download(ctx, url)
}

// Audio sends a spoken WAV answer as a voice note to a Telegram chat, or through the wrapped poster for any other channel.
func (c ChatSlack) Audio(ctx context.Context, channelID, threadTS, name string, content []byte) error {
	return c.ISlack.Audio(ctx, channelID, threadTS, name, content)
}

// Thread posts text in the thread of a Slack message, or replies to the message threadTS of a Telegram chat.
func (c ChatSlack) Thread(ctx context.Context, channelID, threadTS, text string) error {
	chat, ok := domain.TelegramChatOf(channelID)
	if !ok {
		return c.ISlack.Thread(ctx, channelID, threadTS, text)
	}
	if c.Telegram == nil {
		return errors.New("telegram is off: no line goes to a telegram chat")
	}
	replyTo, err := strconv.ParseInt(threadTS, 10, 64)
	if err != nil {
		return fmt.Errorf("telegram message id %q is not a number: %w", threadTS, err)
	}
	return c.Telegram.Send(ctx, chat, replyTo, text)
}
