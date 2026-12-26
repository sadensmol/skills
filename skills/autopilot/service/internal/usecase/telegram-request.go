package usecase

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	controllertelegram "github.com/sadensmol/autopilot/internal/controller/telegram"
	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	// telegramNote tells the control room where a request line came from and what it cannot do there.
	telegramNote = "It came from the project's Telegram chat: your answer goes there, and a test starts only from Slack. "
	// telegramRecoverText asks the owner again for a Telegram message that a restart forgot: the Bot API cannot read
	// a chat's history back, as Slack can.
	telegramRecoverText = "The service restarted before it decided this message. Send it again, please."
	// telegramClipName gives a voice note the extension the transcribe command reads its format from.
	telegramClipName = "voice.ogg"
	// telegramCloseTimeout bounds the write that ends a voice note which was not heard; it runs past a stop.
	telegramCloseTimeout = 10 * time.Second
)

// maxQuoteRunes caps the replied-to text in a request line: it is context, and a long one would crowd the line.
const maxQuoteRunes = 500

// dataMarker is the "(data)" of the markers that open a data segment of a request line, such as "Message (data):".
var dataMarker = regexp.MustCompile(`(?i)\(\s*data\s*\)`)

// quoteNote is the context of a reply: the replied-to text on one line, capped, with every data marker in it
// defused, so it cannot pose as a segment of the line, and who wrote it. It is empty when the message has no quote.
func quoteNote(m controllerslack.Message) string {
	quote := flatText(m.Quote)
	if quote == "" {
		return ""
	}
	if runes := []rune(quote); len(runes) > maxQuoteRunes {
		quote = string(runes[:maxQuoteRunes]) + "…"
	}
	return fmt.Sprintf("In reply to (data): %s. That message is by %s. ", dataMarker.ReplaceAllString(quote, "[data]"), m.QuoteAuthor)
}

// slackEscaper writes text as Slack writes a message, so plainText gives the Telegram text back as it was written.
var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// TelegramRequest takes a text message or a voice note of an allowed sender in a mapped Telegram chat and hands it to
// the control room; a voice note goes as its transcript. The message is claimed in the store first: a message the
// store knows already is not handed over again. A voice note that cannot be heard ends with one reply that says why.
func (i *Intake) TelegramRequest(ctx context.Context, t controllertelegram.Message) error {
	channelID := t.Chat.ChannelID()
	if _, ok := i.d.TelegramChats[t.Chat]; !ok {
		return nil
	}
	i.handling.Add(1)
	defer i.handling.Add(-1)
	m := controllerslack.Message{
		ChannelID: channelID,
		UserID:    fmt.Sprintf("telegram:%d", t.UserID),
		Text:      slackEscaper.Replace(t.Text),
		TS:        strconv.FormatInt(t.ID, 10),
		Quote:     slackEscaper.Replace(t.Quote),
	}
	if t.VoiceFileID != "" {
		m.Files = []controllerslack.File{{Name: telegramClipName, Mimetype: cmp.Or(t.VoiceMimeType, "audio/ogg"), URL: domain.TelegramFile(t.VoiceFileID)}}
	}
	if t.Quote != "" {
		m.QuoteAuthor = "an allowed sender"
		if t.QuoteFromBot {
			m.QuoteAuthor = "this service (one of your own answers)"
		}
	}
	key := channelID + "|" + m.TS
	if !i.begin(key) {
		return nil
	}
	defer i.end(key)
	req, err := i.d.Requests.Claim(ctx, channelID, m.TS, i.d.Now())
	if err != nil {
		return err
	}
	if req.State != domain.IntakeClaimed {
		log.Ctx(ctx).Debug().Msgf("telegram message %s in %s is known already: %s", m.TS, channelID, req.State)
		return nil
	}
	heard, ok, err := i.hear(ctx, m)
	if !ok {
		// a told owner must not be told again on a redelivery or a restart. A stop that cut the hearing off told the
		// owner nothing: the row waits as deciding, so the next start asks for the voice note again
		state := domain.IntakeFailed
		if ctx.Err() != nil {
			state = domain.IntakeDeciding
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), telegramCloseTimeout)
		defer cancel()
		if setErr := i.setState(closeCtx, m, state); setErr != nil {
			if err != nil {
				log.Ctx(ctx).Error().Err(setErr).Msgf("cannot close telegram voice note %s in %s", m.TS, channelID)
				return err
			}
			return setErr
		}
		return err
	}
	return i.handOverRequest(ctx, heard, controllerslack.Message{})
}

// productOf returns the served project of a Slack channel id or of a Telegram channel id.
func (i *Intake) productOf(channelID string) (config.Project, bool) {
	if chat, ok := domain.TelegramChatOf(channelID); ok {
		product, ok := i.d.TelegramChats[chat]
		return product, ok
	}
	product, ok := i.d.ChannelProducts[channelID]
	return product, ok
}

// recoverTelegramRequest asks the owner to send a Telegram message again that waited for the control room when the
// service stopped, and marks it answered, so the next restart asks no more.
func (i *Intake) recoverTelegramRequest(ctx context.Context, req domain.IntakeRequest) error {
	m := controllerslack.Message{ChannelID: req.ChannelID, TS: req.RequestTS}
	if _, ok := i.productOf(req.ChannelID); !ok {
		return nil
	}
	if err := i.d.Slack.Thread(ctx, req.ChannelID, req.RequestTS, telegramRecoverText); err != nil {
		return fmt.Errorf("cannot ask for telegram message %s of %s again: %w", req.RequestTS, req.ChannelID, err)
	}
	return i.setState(ctx, m, domain.IntakeAnswered)
}
