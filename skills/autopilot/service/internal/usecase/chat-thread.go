package usecase

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/sadensmol/autopilot/internal/domain"
)

// ITelegramSender sends a text to a Telegram chat as a reply to one of its messages.
type ITelegramSender interface {
	Send(ctx context.Context, chat domain.TelegramChat, replyTo int64, text string) error
}

// ChatSlack is the Slack poster with Thread routed by channel: a Telegram channel id gets its line in that chat.
type ChatSlack struct {
	ISlack
	Telegram ITelegramSender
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
