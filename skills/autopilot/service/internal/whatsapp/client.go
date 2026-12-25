package whatsapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	DefaultGraphURL = "https://graph.facebook.com/v23.0"
	// windowCode is the Graph error code of a free-form message sent outside the service window.
	windowCode = 131047
	// maxMedia is the largest audio file WhatsApp accepts.
	maxMedia    = 16 << 20
	maxResponse = 1 << 20
	callTimeout = 30 * time.Second
	audioMIME   = "audio/ogg"
	product     = "whatsapp"
	// approvalMode makes each join by invite link wait for an approval: the webhook approves only the owner.
	approvalMode = "approval_required"
)

// ErrOutsideWindow is a free-form send that Meta refused because the group's service window is closed.
var ErrOutsideWindow = errors.New("the service window of the group is closed")

// mediaHosts are the Meta domains that serve media files; a media URL on any other host is never fetched.
var mediaHosts = []string{"fbsbx.com", "facebook.com", "whatsapp.net", "fbcdn.net"}

// APIError is a call that the Cloud API refused.
type APIError struct {
	Status  int
	Code    int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("WhatsApp API refused the call (HTTP %d, code %d): %s", e.Status, e.Code, e.Message)
}

func (e *APIError) Is(target error) bool {
	return target == ErrOutsideWindow && e.Code == windowCode
}

type ClientData struct {
	GraphURL      string
	PhoneNumberID string
	Token         string
	HTTP          *http.Client
}

// Client calls the WhatsApp Business Cloud API for one business phone number.
type Client struct {
	base  string
	phone string
	token string
	http  *http.Client
}

func NewClient(d ClientData) *Client {
	c := &Client{base: strings.TrimRight(d.GraphURL, "/"), phone: d.PhoneNumberID, token: d.Token, http: d.HTTP}
	if c.base == "" {
		c.base = DefaultGraphURL
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: callTimeout}
	}
	return c
}

type SendTemplateData struct {
	GroupID  string
	Name     string
	Language string
	Text     string
}

type sentReply struct {
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
}

func (c *Client) SendText(ctx context.Context, groupID, text string) (string, error) {
	return c.send(ctx, map[string]any{"messaging_product": product, "recipient_type": "group", "to": groupID, "type": "text",
		"text": map[string]any{"body": text}})
}

func (c *Client) SendTemplate(ctx context.Context, d SendTemplateData) (string, error) {
	return c.send(ctx, map[string]any{"messaging_product": product, "recipient_type": "group", "to": d.GroupID, "type": "template",
		"template": map[string]any{"name": d.Name, "language": map[string]any{"code": d.Language}, "components": []any{
			map[string]any{"type": "body", "parameters": []any{map[string]any{"type": "text", "text": d.Text}}}}}})
}

func (c *Client) SendAudio(ctx context.Context, groupID, mediaID string) (string, error) {
	return c.send(ctx, map[string]any{"messaging_product": product, "recipient_type": "group", "to": groupID, "type": "audio",
		"audio": map[string]any{"id": mediaID}})
}

func (c *Client) send(ctx context.Context, message map[string]any) (string, error) {
	var reply sentReply
	if err := c.callJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%s/messages", c.base, c.phone), message, &reply); err != nil {
		return "", fmt.Errorf("cannot send a %s message to group %s: %w", message["type"], message["to"], err)
	}
	if len(reply.Messages) == 0 {
		return "", nil
	}
	return reply.Messages[0].ID, nil
}

// UploadAudio uploads an Ogg/Opus file and returns its media id.
func (c *Client) UploadAudio(ctx context.Context, name string, ogg []byte) (string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, field := range [][2]string{{"messaging_product", product}, {"type", audioMIME}} {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return "", fmt.Errorf("cannot write the upload form: %w", err)
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, name))
	header.Set("Content-Type", audioMIME)
	part, err := form.CreatePart(header)
	if err != nil {
		return "", fmt.Errorf("cannot write the upload form: %w", err)
	}
	if _, err := part.Write(ogg); err != nil {
		return "", fmt.Errorf("cannot write the upload form: %w", err)
	}
	if err := form.Close(); err != nil {
		return "", fmt.Errorf("cannot write the upload form: %w", err)
	}
	var reply struct {
		ID string `json:"id"`
	}
	if err := c.call(ctx, http.MethodPost, fmt.Sprintf("%s/%s/media", c.base, c.phone), &body, form.FormDataContentType(), &reply); err != nil {
		return "", fmt.Errorf("cannot upload audio %s: %w", name, err)
	}
	return reply.ID, nil
}

// MediaURL resolves a media id to the short-lived URL of its file.
func (c *Client) MediaURL(ctx context.Context, mediaID string) (string, error) {
	var reply struct {
		URL string `json:"url"`
	}
	if err := c.call(ctx, http.MethodGet, fmt.Sprintf("%s/%s", c.base, url.PathEscape(mediaID)), nil, "", &reply); err != nil {
		return "", fmt.Errorf("cannot resolve media %s: %w", mediaID, err)
	}
	if reply.URL == "" {
		return "", fmt.Errorf("media %s has no URL", mediaID)
	}
	return reply.URL, nil
}

// Download reads a media file from a Meta media URL; any other URL is refused before a request is made.
func (c *Client) Download(ctx context.Context, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || !metaHost(u.Hostname()) {
		return nil, fmt.Errorf("media URL on host %q is not a Meta media host", hostOf(u))
	}
	req, err := c.request(ctx, http.MethodGet, rawURL, nil, "")
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot download media from %s: %w", u.Hostname(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cannot download media from %s: %w", u.Hostname(), apiError(resp))
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxMedia+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read media from %s: %w", u.Hostname(), err)
	}
	if len(content) > maxMedia {
		return nil, fmt.Errorf("media from %s is larger than %d MB", u.Hostname(), maxMedia>>20)
	}
	return content, nil
}

func (c *Client) CreateGroup(ctx context.Context, subject string) error {
	body := map[string]any{"messaging_product": product, "subject": subject, "join_approval_mode": approvalMode}
	if err := c.callJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%s/groups", c.base, c.phone), body, nil); err != nil {
		return fmt.Errorf("cannot create WhatsApp group %q: %w", subject, err)
	}
	return nil
}

// ApproveJoinRequest lets one pending join request into a group.
func (c *Client) ApproveJoinRequest(ctx context.Context, groupID, requestID string) error {
	body := map[string]any{"messaging_product": product, "join_requests": []string{requestID}}
	if err := c.callJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%s/join_requests", c.base, url.PathEscape(groupID)), body, nil); err != nil {
		return fmt.Errorf("cannot approve join request %s of WhatsApp group %s: %w", requestID, groupID, err)
	}
	return nil
}

func (c *Client) Groups(ctx context.Context) ([]domain.WhatsAppGroup, error) {
	var reply struct {
		Data struct {
			Groups []struct {
				ID      string `json:"id"`
				Subject string `json:"subject"`
			} `json:"groups"`
		} `json:"data"`
	}
	if err := c.call(ctx, http.MethodGet, fmt.Sprintf("%s/%s/groups?limit=1024", c.base, c.phone), nil, "", &reply); err != nil {
		return nil, fmt.Errorf("cannot list the WhatsApp groups: %w", err)
	}
	groups := make([]domain.WhatsAppGroup, 0, len(reply.Data.Groups))
	for _, g := range reply.Data.Groups {
		groups = append(groups, domain.WhatsAppGroup{ID: g.ID, Subject: g.Subject})
	}
	return groups, nil
}

func (c *Client) InviteLink(ctx context.Context, groupID string) (string, error) {
	var reply struct {
		InviteLink string `json:"invite_link"`
	}
	if err := c.call(ctx, http.MethodGet, fmt.Sprintf("%s/%s/invite_link", c.base, url.PathEscape(groupID)), nil, "", &reply); err != nil {
		return "", fmt.Errorf("cannot read the invite link of WhatsApp group %s: %w", groupID, err)
	}
	return reply.InviteLink, nil
}

func (c *Client) callJSON(ctx context.Context, method, target string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("cannot encode the request: %w", err)
	}
	return c.call(ctx, method, target, bytes.NewReader(raw), "application/json", out)
}

func (c *Client) call(ctx context.Context, method, target string, body io.Reader, contentType string, out any) error {
	req, err := c.request(ctx, method, target, body, contentType)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return fmt.Errorf("cannot reach the WhatsApp API: %w", uerr.Err)
		}
		return fmt.Errorf("cannot reach the WhatsApp API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return apiError(resp)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(out); err != nil {
		return fmt.Errorf("cannot read the WhatsApp API answer: %w", err)
	}
	return nil
}

func (c *Client) request(ctx context.Context, method, target string, body io.Reader, contentType string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, fmt.Errorf("cannot make a WhatsApp API request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.token))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req, nil
}

func apiError(resp *http.Response) error {
	var reply struct {
		Error struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil || json.Unmarshal(raw, &reply) != nil || reply.Error.Message == "" {
		return &APIError{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
	}
	return &APIError{Status: resp.StatusCode, Code: reply.Error.Code, Message: reply.Error.Message}
}

func metaHost(host string) bool {
	for _, domainName := range mediaHosts {
		if host == domainName || strings.HasSuffix(host, fmt.Sprintf(".%s", domainName)) {
			return true
		}
	}
	return false
}

func hostOf(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Hostname()
}
