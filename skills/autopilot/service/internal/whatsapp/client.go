package whatsapp

import (
	"context"
	"errors"
	"net/http"

	"github.com/sadensmol/autopilot/internal/domain"
)

const DefaultGraphURL = "https://graph.facebook.com/v23.0"

// ErrOutsideWindow is a free-form send that Meta refused because the group's service window is closed.
var ErrOutsideWindow = errors.New("the service window of the group is closed")

type ClientData struct {
	GraphURL      string
	PhoneNumberID string
	Token         string
	HTTP          *http.Client
}

// Client calls the WhatsApp Business Cloud API for one business phone number.
type Client struct {
	d ClientData
}

func NewClient(d ClientData) *Client {
	return &Client{d: d}
}

type SendTemplateData struct {
	GroupID  string
	Name     string
	Language string
	Text     string
}

func (c *Client) SendText(ctx context.Context, groupID, text string) (string, error) {
	return "", nil
}

func (c *Client) SendTemplate(ctx context.Context, d SendTemplateData) (string, error) {
	return "", nil
}

func (c *Client) UploadAudio(ctx context.Context, name string, ogg []byte) (string, error) {
	return "", nil
}

func (c *Client) SendAudio(ctx context.Context, groupID, mediaID string) (string, error) {
	return "", nil
}

func (c *Client) MediaURL(ctx context.Context, mediaID string) (string, error) {
	return "", nil
}

func (c *Client) Download(ctx context.Context, url string) ([]byte, error) {
	return nil, nil
}

func (c *Client) CreateGroup(ctx context.Context, subject string) error {
	return nil
}

func (c *Client) Groups(ctx context.Context) ([]domain.WhatsAppGroup, error) {
	return nil, nil
}

func (c *Client) InviteLink(ctx context.Context, groupID string) (string, error) {
	return "", nil
}
