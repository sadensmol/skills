package domain

// TelegramChat is the id of a Telegram chat that a project maps; a group or supergroup id is negative.
type TelegramChat int64

// ChannelID is the channel id under which the intake stores the chat's messages: telegram:<chat id>.
func (c TelegramChat) ChannelID() string {
	return ""
}

// TelegramChatOf reads the chat of a channel id that ChannelID made; it is false for a Slack channel id.
func TelegramChatOf(channelID string) (TelegramChat, bool) {
	return 0, false
}
