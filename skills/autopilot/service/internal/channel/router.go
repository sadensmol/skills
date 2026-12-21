package channel

import (
	"context"
	"time"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/whatsapp"
)

type IMessageStore interface {
	Find(ctx context.Context, channelID domain.ChannelID, ts string) (domain.ChannelMessage, error)
	LastTakenAt(ctx context.Context, channelID domain.ChannelID) (time.Time, error)
}

type RouterData struct {
	Slack    *slackpost.Poster
	WhatsApp *whatsapp.Client
	Messages IMessageStore
	Registry config.Registry
	// ConvertAudio turns the spoken WAV answer into Ogg/Opus for WhatsApp.
	ConvertAudio  []string
	EventTemplate config.EventTemplate
	Now           func() time.Time
}

// Router sends each line to the transport of its channel: Slack for a Slack channel id, WhatsApp for whatsapp:<group>.
type Router struct {
	d RouterData
}

func NewRouter(d RouterData) *Router {
	return &Router{d: d}
}

// Broadcast sends a general run event of the project, named by its Slack channel, to each of its non-Slack channels.
func (r *Router) Broadcast(ctx context.Context, product, text string) {
}

func (r *Router) Thread(ctx context.Context, channelID, threadTS, text string) error {
	return nil
}

func (r *Router) Post(ctx context.Context, channelID, text string) (string, error) {
	return "", nil
}

func (r *Router) React(ctx context.Context, channelID, ts, name string) error {
	return nil
}

func (r *Router) Unreact(ctx context.Context, channelID, ts, name string) error {
	return nil
}

func (r *Router) Permalink(ctx context.Context, channelID, ts string) (string, error) {
	return "", nil
}

func (r *Router) Message(ctx context.Context, channelID, ts string) (slackpost.Message, error) {
	return slackpost.Message{}, nil
}

func (r *Router) Reply(ctx context.Context, channelID, threadTS, ts string) (slackpost.Message, error) {
	return slackpost.Message{}, nil
}

func (r *Router) Download(ctx context.Context, url string) ([]byte, error) {
	return nil, nil
}

func (r *Router) Audio(ctx context.Context, channelID, threadTS, name string, content []byte) error {
	return nil
}

func (r *Router) Card(ctx context.Context, channelID, threadTS string, c slackpost.Card) (string, error) {
	return "", nil
}

func (r *Router) BugCard(ctx context.Context, channelID string, c slackpost.BugCard) (string, error) {
	return "", nil
}

func (r *Router) CloseBugCard(ctx context.Context, channelID, ts, text, state string) error {
	return nil
}

func (r *Router) Board(ctx context.Context, channelID, threadTS string, b slackpost.Board) error {
	return nil
}

func (r *Router) CloseBoardRow(ctx context.Context, row slackpost.BoardRow, state string) error {
	return nil
}
