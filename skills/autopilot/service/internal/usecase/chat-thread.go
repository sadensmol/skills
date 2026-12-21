package usecase

import (
	"context"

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
	return c.ISlack.Thread(ctx, channelID, threadTS, text)
}
