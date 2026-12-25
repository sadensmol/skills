package telegram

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
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/sadensmol/autopilot/internal/domain"
)

// DefaultEndpoint is the Telegram Bot API.
const DefaultEndpoint = "https://api.telegram.org"

const (
	// maxMessageUnits is the most UTF-16 code units Telegram takes in one message.
	maxMessageUnits = 4096
	// maxFileBytes is the largest file a bot can download from Telegram.
	maxFileBytes = 20 << 20
	voiceNoteName = "answer.ogg"
)

// Update is one update of getUpdates; Message is nil for every kind the service does not read.
type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

// Message is a Telegram message; From is nil for a message sent on behalf of a channel. ForwardOrigin is set when
// the message is forwarded: its text is then another person's words, though From is the one who forwarded it.
type Message struct {
	MessageID      int64          `json:"message_id"`
	From           *User          `json:"from"`
	Chat           Chat           `json:"chat"`
	Text           string         `json:"text"`
	ReplyToMessage *Message       `json:"reply_to_message"`
	ForwardOrigin  *MessageOrigin `json:"forward_origin"`
	// Voice is the voice note of the message; nil for every other message.
	Voice *Voice `json:"voice"`
	// Caption is the text under a voice note or another file.
	Caption string `json:"caption"`
}

// Voice is a voice note: FileID downloads it with getFile.
type Voice struct {
	FileID   string `json:"file_id"`
	Duration int    `json:"duration"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

// MessageOrigin is where a forwarded message came from: user, hidden_user, chat or channel.
type MessageOrigin struct {
	Type string `json:"type"`
}

type User struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// APIError is a call that Telegram answered with a failure; Description is empty when the body was not Telegram's.
type APIError struct {
	Method      string
	Status      int
	Description string
	// RetryAfter is how long Telegram asks to wait before the next call; zero when it asks nothing.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	if e.Description == "" {
		return fmt.Sprintf("telegram %s: HTTP %d", e.Method, e.Status)
	}
	return fmt.Sprintf("telegram %s: %s (HTTP %d)", e.Method, e.Description, e.Status)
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
	return &Client{endpoint: strings.TrimRight(endpoint, "/"), token: token, http: httpClient}
}

// Me reads the bot's own user: the service knows its own messages by its id.
func (c *Client) Me(ctx context.Context) (User, error) {
	var me User
	if err := c.call(ctx, "getMe", map[string]any{}, &me); err != nil {
		return User{}, err
	}
	return me, nil
}

// Updates long-polls getUpdates for the messages from offset on, waiting up to wait for one.
func (c *Client) Updates(ctx context.Context, offset int64, wait time.Duration) ([]Update, error) {
	params := map[string]any{
		"offset":          offset,
		"timeout":         int(wait.Seconds()),
		"allowed_updates": []string{"message"},
	}
	updates := []Update{}
	if err := c.call(ctx, "getUpdates", params, &updates); err != nil {
		return nil, err
	}
	return updates, nil
}

// Send sends text to the chat as a reply to message replyTo, split into several messages when it is too long for one.
// It stops at the first part that fails, so the parts that arrive are in order.
func (c *Client) Send(ctx context.Context, chat domain.TelegramChat, replyTo int64, text string) error {
	parts := split(text, maxMessageUnits)
	if len(parts) == 0 {
		return errors.New("telegram sendMessage: the text is empty")
	}
	for n, part := range parts {
		params := map[string]any{
			"chat_id":          int64(chat),
			"text":             part,
			"reply_parameters": map[string]any{"message_id": replyTo, "allow_sending_without_reply": true},
		}
		if err := c.call(ctx, "sendMessage", params, nil); err != nil {
			return fmt.Errorf("cannot send part %d of %d to telegram chat %d: %w", n+1, len(parts), chat, err)
		}
	}
	return nil
}

// Download reads the file of fileID: getFile tells its path, then the file link of the bot serves it. A file over
// 20 MB is refused, as Telegram serves no larger file to a bot.
func (c *Client) Download(ctx context.Context, fileID string) ([]byte, error) {
	var file struct {
		FileSize int64  `json:"file_size"`
		FilePath string `json:"file_path"`
	}
	if err := c.call(ctx, "getFile", map[string]any{"file_id": fileID}, &file); err != nil {
		return nil, err
	}
	if file.FilePath == "" {
		return nil, fmt.Errorf("telegram getFile gave no path for file %s", fileID)
	}
	if file.FileSize > maxFileBytes {
		return nil, fmt.Errorf("telegram file %s has %d bytes: a bot can download at most %d", fileID, file.FileSize, maxFileBytes)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/file/bot%s/%s", c.endpoint, c.token, file.FilePath), nil)
	if err != nil {
		// the error of a bad URL quotes the URL, which holds the token
		return nil, fmt.Errorf("cannot build the download request of telegram file %s: check the endpoint", fileID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			// a url.Error prints the URL, and the URL holds the token
			err = urlErr.Err
		}
		return nil, fmt.Errorf("telegram file %s download failed: %w", fileID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegram file %s download failed: HTTP %d", fileID, resp.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read telegram file %s: %w", fileID, err)
	}
	if len(content) > maxFileBytes {
		return nil, fmt.Errorf("telegram file %s is over %d bytes: a bot can download at most that", fileID, maxFileBytes)
	}
	return content, nil
}

// SendVoice sends an Ogg/Opus voice note to the chat as a reply to message replyTo.
func (c *Client) SendVoice(ctx context.Context, chat domain.TelegramChat, replyTo int64, ogg []byte) error {
	reply, err := json.Marshal(map[string]any{"message_id": replyTo, "allow_sending_without_reply": true})
	if err != nil {
		return fmt.Errorf("cannot encode the reply of a telegram voice note: %w", err)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, field := range [][2]string{{"chat_id", strconv.FormatInt(int64(chat), 10)}, {"reply_parameters", string(reply)}} {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return fmt.Errorf("cannot write field %s of a telegram voice note: %w", field[0], err)
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="voice"; filename=%q`, voiceNoteName))
	header.Set("Content-Type", "audio/ogg")
	part, err := form.CreatePart(header)
	if err != nil {
		return fmt.Errorf("cannot add the audio of a telegram voice note: %w", err)
	}
	if _, err := part.Write(ogg); err != nil {
		return fmt.Errorf("cannot write the audio of a telegram voice note: %w", err)
	}
	if err := form.Close(); err != nil {
		return fmt.Errorf("cannot end the form of a telegram voice note: %w", err)
	}
	if err := c.post(ctx, "sendVoice", form.FormDataContentType(), &body, nil); err != nil {
		return fmt.Errorf("cannot send a voice note to telegram chat %d: %w", chat, err)
	}
	return nil
}

// call posts params as JSON to method and decodes the result into out, when out is not nil.
func (c *Client) call(ctx context.Context, method string, params map[string]any, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("cannot encode telegram %s request: %w", method, err)
	}
	return c.post(ctx, method, "application/json", bytes.NewReader(body), out)
}

// post sends body of contentType to method and decodes the result into out, when out is not nil.
func (c *Client) post(ctx context.Context, method, contentType string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/bot%s/%s", c.endpoint, c.token, method), body)
	if err != nil {
		// the error of a bad URL quotes the URL, which holds the token
		return fmt.Errorf("cannot build telegram %s request: check the endpoint", method)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.http.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			// a url.Error prints the URL, and the URL holds the token
			err = urlErr.Err
		}
		return fmt.Errorf("telegram %s request failed: %w", method, err)
	}
	defer resp.Body.Close()
	var reply struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("cannot read telegram %s reply: %w", method, err)
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		if resp.StatusCode != http.StatusOK {
			return &APIError{Method: method, Status: resp.StatusCode}
		}
		return fmt.Errorf("cannot decode telegram %s reply of %d bytes: %w", method, len(raw), err)
	}
	if !reply.OK {
		return &APIError{
			Method:      method,
			Status:      resp.StatusCode,
			Description: reply.Description,
			RetryAfter:  time.Duration(reply.Parameters.RetryAfter) * time.Second,
		}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(reply.Result, out); err != nil {
		return fmt.Errorf("cannot decode telegram %s result: %w", method, err)
	}
	return nil
}

// split cuts text into parts of at most limit UTF-16 code units, never inside a character. A part ends at the last
// line break of its second half when there is one; that line break is dropped.
func split(text string, limit int) []string {
	var parts []string
	for text != "" {
		units, cut, lastBreak := 0, len(text), -1
		for i, r := range text {
			size := utf16.RuneLen(r)
			if size < 0 {
				size = 1
			}
			if units+size > limit {
				cut = i
				break
			}
			if r == '\n' && units >= limit/2 {
				lastBreak = i
			}
			units += size
		}
		if cut == len(text) {
			parts = append(parts, text)
			break
		}
		if lastBreak > 0 {
			parts = append(parts, text[:lastBreak])
			text = text[lastBreak+utf8.RuneLen('\n'):]
			continue
		}
		parts = append(parts, text[:cut])
		text = text[cut:]
	}
	return parts
}
