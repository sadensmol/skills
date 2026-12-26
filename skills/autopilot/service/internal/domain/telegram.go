package domain

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// telegramChannelPrefix leads the channel id of a Telegram chat; a Slack channel id never holds a colon.
	telegramChannelPrefix = "telegram:"
	// telegramFilePrefix leads the download reference of a Telegram file; a Slack file link holds "://", and a
	// WhatsApp media id is digits.
	telegramFilePrefix = "telegram-file:"
)

// TelegramChat is the id of a Telegram chat that a project maps; a group or supergroup id is negative.
type TelegramChat int64

// ChannelID is the channel id under which the intake stores the chat's messages: telegram:<chat id>.
func (c TelegramChat) ChannelID() string {
	return fmt.Sprintf("%s%d", telegramChannelPrefix, int64(c))
}

// TelegramFile is the download reference of a Telegram file: telegram-file:<file id>.
func TelegramFile(fileID string) string {
	return fmt.Sprintf("%s%s", telegramFilePrefix, fileID)
}

// TelegramFileOf reads the file id of a reference that TelegramFile made; it is false for any other link.
func TelegramFileOf(url string) (string, bool) {
	id, ok := strings.CutPrefix(url, telegramFilePrefix)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

// TelegramChatOf reads the chat of a channel id that ChannelID made; it is false for a Slack channel id.
func TelegramChatOf(channelID string) (TelegramChat, bool) {
	id, ok := strings.CutPrefix(channelID, telegramChannelPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return TelegramChat(n), true
}
