package usecase

import (
	"context"

	controllertelegram "github.com/sadensmol/autopilot/internal/controller/telegram"
)

// TelegramRequest takes a text message of an allowed sender in a mapped Telegram chat and hands it to the control room.
func (i *Intake) TelegramRequest(ctx context.Context, m controllertelegram.Message) error {
	return nil
}
