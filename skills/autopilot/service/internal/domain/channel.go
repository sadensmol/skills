package domain

import "time"

type ChannelKind string

const (
	ChannelSlack    ChannelKind = "slack"
	ChannelWhatsApp ChannelKind = "whatsapp"
)

// ChannelID is the channel of a message: a Slack channel id as it is, or whatsapp:<group id>.
type ChannelID string

func (c ChannelID) Kind() ChannelKind {
	return ""
}

func (c ChannelID) WhatsAppGroup() string {
	return ""
}

func WhatsAppChannel(groupID string) ChannelID {
	return ""
}

// ChannelMessage is an accepted owner message of a channel that has no API to read it again.
type ChannelMessage struct {
	ChannelID ChannelID
	TS        string
	UserID    string
	Text      string
	Files     []ChannelFile
	TakenAt   time.Time
}

// ChannelFile is a file of a ChannelMessage; URL holds the WhatsApp media id.
type ChannelFile struct {
	Name     string
	Mimetype string
	URL      string
}

type WhatsAppGroup struct {
	ID      string
	Subject string
}
