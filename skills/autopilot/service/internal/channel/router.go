package channel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/whatsapp"
)

const (
	// serviceWindow is how long after the owner's last message a group takes free-form messages.
	serviceWindow = 24 * time.Hour
	voiceNoteName = "answer.ogg"
	// stderrLimit bounds the converter output that a failure line quotes.
	stderrLimit = 300
)

var errWhatsAppOff = errors.New("WhatsApp is off: the service has no whatsapp settings")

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
// A failure is logged: the Slack post of the event is its main copy.
func (r *Router) Broadcast(ctx context.Context, product, text string) {
	if r.d.WhatsApp == nil {
		return
	}
	p, ok := r.d.Registry.Project(product)
	if !ok || p.WhatsAppGroup == "" {
		return
	}
	channelID := domain.WhatsAppChannel(p.WhatsAppGroup)
	last, err := r.d.Messages.LastTakenAt(ctx, channelID)
	if err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot copy an event of #%s to %s", product, channelID)
		return
	}
	if last.IsZero() || r.d.Now().Sub(last) >= serviceWindow {
		r.template(ctx, p, text, "its service window is closed")
		return
	}
	err = r.sendText(ctx, p.WhatsAppGroup, text)
	if errors.Is(err, whatsapp.ErrOutsideWindow) {
		r.template(ctx, p, text, "Meta refused it outside the service window")
		return
	}
	if err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot copy an event of #%s to %s", product, channelID)
	}
}

// template sends an event as the approved template, or skips it for the group when no template is set.
func (r *Router) template(ctx context.Context, p config.Project, text, why string) {
	t := r.d.EventTemplate
	if t.Name == "" {
		log.Ctx(ctx).Info().Msgf("skipped an event of #%s for WhatsApp group %s: %s and no event_template is set", p.SlackChannel, p.WhatsAppGroup, why)
		return
	}
	if _, err := r.d.WhatsApp.SendTemplate(ctx, whatsapp.SendTemplateData{GroupID: p.WhatsAppGroup, Name: t.Name, Language: t.Language,
		Text: plain(text)}); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot copy an event of #%s to WhatsApp group %s as template %s", p.SlackChannel, p.WhatsAppGroup, t.Name)
	}
}

// sendText sends a Slack line to a group as plain text, in parts of at most 4096 characters; it returns the id of the
// last part.
func (r *Router) sendText(ctx context.Context, group, text string) error {
	_, err := r.sendTextID(ctx, group, text)
	return err
}

func (r *Router) sendTextID(ctx context.Context, group, text string) (string, error) {
	if r.d.WhatsApp == nil {
		return "", errWhatsAppOff
	}
	var id string
	for _, part := range split(plain(text)) {
		var err error
		if id, err = r.d.WhatsApp.SendText(ctx, group, part); err != nil {
			return "", err
		}
	}
	return id, nil
}

func unsupported(action string, channelID string) error {
	return fmt.Errorf("%s is not supported in %s", action, channelID)
}

func (r *Router) Thread(ctx context.Context, channelID, threadTS, text string) error {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return r.sendText(ctx, domain.ChannelID(channelID).WhatsAppGroup(), text)
	case domain.ChannelSlack:
		return r.d.Slack.Thread(ctx, channelID, threadTS, text)
	}
	return unsupported("a thread line", channelID)
}

func (r *Router) Post(ctx context.Context, channelID, text string) (string, error) {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return r.sendTextID(ctx, domain.ChannelID(channelID).WhatsAppGroup(), text)
	case domain.ChannelSlack:
		return r.d.Slack.Post(ctx, channelID, text)
	}
	return "", unsupported("a post", channelID)
}

// React marks a Slack message; WhatsApp groups get no reaction.
func (r *Router) React(ctx context.Context, channelID, ts, name string) error {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return nil
	case domain.ChannelSlack:
		return r.d.Slack.React(ctx, channelID, ts, name)
	}
	return unsupported("a reaction", channelID)
}

func (r *Router) Unreact(ctx context.Context, channelID, ts, name string) error {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return nil
	case domain.ChannelSlack:
		return r.d.Slack.Unreact(ctx, channelID, ts, name)
	}
	return unsupported("a reaction", channelID)
}

// Permalink is the Slack link of a message; a WhatsApp message has no link, so it is named by its id.
func (r *Router) Permalink(ctx context.Context, channelID, ts string) (string, error) {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return fmt.Sprintf("WhatsApp message %s", ts), nil
	case domain.ChannelSlack:
		return r.d.Slack.Permalink(ctx, channelID, ts)
	}
	return "", unsupported("a link", channelID)
}

// Message reads a message again: from Slack, or from the store for a WhatsApp message.
func (r *Router) Message(ctx context.Context, channelID, ts string) (slackpost.Message, error) {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		m, err := r.d.Messages.Find(ctx, domain.ChannelID(channelID), ts)
		if err != nil {
			return slackpost.Message{}, err
		}
		read := slackpost.Message{Text: m.Text, UserID: m.UserID}
		for _, f := range m.Files {
			read.Files = append(read.Files, slackpost.File{Name: f.Name, Mimetype: f.Mimetype, URL: f.URL})
		}
		return read, nil
	case domain.ChannelSlack:
		return r.d.Slack.Message(ctx, channelID, ts)
	}
	return slackpost.Message{}, unsupported("reading a message", channelID)
}

// Reply reads a thread reply; WhatsApp groups have no threads.
func (r *Router) Reply(ctx context.Context, channelID, threadTS, ts string) (slackpost.Message, error) {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return slackpost.Message{}, fmt.Errorf("reply %s in %s: %w", ts, channelID, domain.ErrNotFound)
	case domain.ChannelSlack:
		return r.d.Slack.Reply(ctx, channelID, threadTS, ts)
	}
	return slackpost.Message{}, unsupported("reading a reply", channelID)
}

// Download reads a file: a Slack file by its URL, or a WhatsApp media file by its media id.
func (r *Router) Download(ctx context.Context, url string) ([]byte, error) {
	if strings.Contains(url, "://") {
		return r.d.Slack.Download(ctx, url)
	}
	if r.d.WhatsApp == nil {
		return nil, errWhatsAppOff
	}
	mediaURL, err := r.d.WhatsApp.MediaURL(ctx, url)
	if err != nil {
		return nil, err
	}
	return r.d.WhatsApp.Download(ctx, mediaURL)
}

// Audio posts a spoken answer: a Slack file, or a WhatsApp voice note converted from WAV to Ogg/Opus.
func (r *Router) Audio(ctx context.Context, channelID, threadTS, name string, content []byte) error {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return r.voiceNote(ctx, domain.ChannelID(channelID).WhatsAppGroup(), content)
	case domain.ChannelSlack:
		return r.d.Slack.Audio(ctx, channelID, threadTS, name, content)
	}
	return unsupported("audio", channelID)
}

func (r *Router) voiceNote(ctx context.Context, group string, wav []byte) error {
	if r.d.WhatsApp == nil {
		return errWhatsAppOff
	}
	ogg, err := r.convert(ctx, wav)
	if err != nil {
		return err
	}
	mediaID, err := r.d.WhatsApp.UploadAudio(ctx, voiceNoteName, ogg)
	if err != nil {
		return err
	}
	_, err = r.d.WhatsApp.SendAudio(ctx, group, mediaID)
	return err
}

// convert runs whatsapp.convert_audio, without a shell, on a WAV file and reads the Ogg/Opus file it writes.
func (r *Router) convert(ctx context.Context, wav []byte) ([]byte, error) {
	if len(r.d.ConvertAudio) == 0 {
		return nil, errors.New("cannot convert the voice answer: whatsapp.convert_audio is not set")
	}
	dir, err := os.MkdirTemp("", "autopilot-voice-*")
	if err != nil {
		return nil, fmt.Errorf("cannot make a folder for the voice answer: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot remove the voice answer folder %s", dir)
		}
	}()
	in, out := filepath.Join(dir, "answer.wav"), filepath.Join(dir, voiceNoteName)
	if err := os.WriteFile(in, wav, 0o600); err != nil {
		return nil, fmt.Errorf("cannot write the voice answer: %w", err)
	}
	args := make([]string, 0, len(r.d.ConvertAudio))
	for _, a := range r.d.ConvertAudio {
		args = append(args, strings.NewReplacer("{in}", in, "{out}", out).Replace(a))
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > stderrLimit {
			detail = detail[:stderrLimit]
		}
		return nil, fmt.Errorf("cannot convert the voice answer to Ogg/Opus (%s): %w", detail, err)
	}
	ogg, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("cannot read the converted voice answer: %w", err)
	}
	return ogg, nil
}

// Card posts a run card: Slack blocks, or its lines as text in WhatsApp.
func (r *Router) Card(ctx context.Context, channelID, threadTS string, c slackpost.Card) (string, error) {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return r.sendTextID(ctx, domain.ChannelID(channelID).WhatsAppGroup(), cardText(c))
	case domain.ChannelSlack:
		return r.d.Slack.Card(ctx, channelID, threadTS, c)
	}
	return "", unsupported("a card", channelID)
}

func (r *Router) BugCard(ctx context.Context, channelID string, c slackpost.BugCard) (string, error) {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return "", unsupported("a bug card", channelID)
	case domain.ChannelSlack:
		return r.d.Slack.BugCard(ctx, channelID, c)
	}
	return "", unsupported("a bug card", channelID)
}

func (r *Router) CloseBugCard(ctx context.Context, channelID, ts, text, state string) error {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return unsupported("a bug card", channelID)
	case domain.ChannelSlack:
		return r.d.Slack.CloseBugCard(ctx, channelID, ts, text, state)
	}
	return unsupported("a bug card", channelID)
}

// Board posts the status board: Slack blocks with buttons, or text with links in WhatsApp.
func (r *Router) Board(ctx context.Context, channelID, threadTS string, b slackpost.Board) error {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return r.sendText(ctx, domain.ChannelID(channelID).WhatsAppGroup(), boardText(b))
	case domain.ChannelSlack:
		return r.d.Slack.Board(ctx, channelID, threadTS, b)
	}
	return unsupported("a status board", channelID)
}

func (r *Router) CloseBoardRow(ctx context.Context, row slackpost.BoardRow, state string) error {
	switch domain.ChannelID(row.ChannelID).Kind() {
	case domain.ChannelWhatsApp:
		return unsupported("a board button", row.ChannelID)
	case domain.ChannelSlack:
		return r.d.Slack.CloseBoardRow(ctx, row, state)
	}
	return unsupported("a board button", row.ChannelID)
}

// CardSummary reads a posted Slack card back; WhatsApp texts are not cards.
func (r *Router) CardSummary(ctx context.Context, location slackpost.CardLocation) (string, error) {
	switch domain.ChannelID(location.ChannelID).Kind() {
	case domain.ChannelWhatsApp:
		return "", unsupported("a card", location.ChannelID)
	case domain.ChannelSlack:
		return r.d.Slack.CardSummary(ctx, location)
	}
	return "", unsupported("a card", location.ChannelID)
}

// CloseCard replaces the buttons of a Slack card with a state line; WhatsApp texts have no buttons.
func (r *Router) CloseCard(ctx context.Context, location slackpost.CardLocation, state string) error {
	switch domain.ChannelID(location.ChannelID).Kind() {
	case domain.ChannelWhatsApp:
		return unsupported("a card", location.ChannelID)
	case domain.ChannelSlack:
		return r.d.Slack.CloseCard(ctx, location, state)
	}
	return unsupported("a card", location.ChannelID)
}
