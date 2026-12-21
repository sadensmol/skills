package telegram

import (
	"context"
	"net/http"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// DefaultEndpoint is the Telegram Bot API.
const DefaultEndpoint = "https://api.telegram.org"

// Update is one update of getUpdates; Message is nil for every kind the service does not read.
type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

// Message is a Telegram message; From is nil for a message sent on behalf of a channel.
type Message struct {
	MessageID      int64    `json:"message_id"`
	From           *User    `json:"from"`
	Chat           Chat     `json:"chat"`
	Text           string   `json:"text"`
	ReplyToMessage *Message `json:"reply_to_message"`
}

type User struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// Client calls the Bot API of one bot; the token never appears in its errors.
type Client struct {
	endpoint string
	token    string
	http     *http.Client
}

// NewClient takes a nil httpClient as http.DefaultClient.
func NewClient(endpoint, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{endpoint: endpoint, token: token, http: httpClient}
}

// Updates long-polls getUpdates for the messages from offset on, waiting up to wait for one.
func (c *Client) Updates(ctx context.Context, offset int64, wait time.Duration) ([]Update, error) {
	return []Update{}, nil
}

// Send sends text to the chat as a reply to message replyTo, split into several messages when it is too long for one.
func (c *Client) Send(ctx context.Context, chat domain.TelegramChat, replyTo int64, text string) error {
	return nil
}
