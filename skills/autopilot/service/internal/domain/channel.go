package domain

import (
	"fmt"
	"strings"
	"time"
)

const whatsAppPrefix = "whatsapp:"

type ChannelKind string

const (
	ChannelSlack    ChannelKind = "slack"
	ChannelWhatsApp ChannelKind = "whatsapp"
)

// ChannelID is the channel of a message: a Slack channel id as it is, or whatsapp:<group id>.
type ChannelID string

func (c ChannelID) Kind() ChannelKind {
	if strings.HasPrefix(string(c), whatsAppPrefix) {
		return ChannelWhatsApp
	}
	return ChannelSlack
}

// WhatsAppGroup is the group id of a WhatsApp channel; empty for any other channel.
func (c ChannelID) WhatsAppGroup() string {
	group, ok := strings.CutPrefix(string(c), whatsAppPrefix)
	if !ok {
		return ""
	}
	return group
}

func WhatsAppChannel(groupID string) ChannelID {
	return ChannelID(fmt.Sprintf("%s%s", whatsAppPrefix, groupID))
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
