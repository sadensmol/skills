package slackpost

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/slack-go/slack"
)

type CardLocation struct {
	ChannelID string
	ThreadTS string
	TS string
}

// ICardCloseGate decides when a card close may reach Slack and records its outcome.
type ICardCloseGate interface {
	Close(ctx context.Context, location CardLocation, close func(context.Context) error) error
}

// GateCardCloses sends every later card close through gate; the service sets it once, before any close.
func (p *Poster) GateCardCloses(gate ICardCloseGate) {
	p.gate = gate
}

func (p *Poster) CloseCard(ctx context.Context, location CardLocation, state string) error {
	if p.gate == nil {
		return p.closeCard(ctx, location, state)
	}
	return p.gate.Close(ctx, location, func(ctx context.Context) error {
		return p.closeCard(ctx, location, state)
	})
}

func (p *Poster) closeCard(ctx context.Context, location CardLocation, state string) error {
	message, err := p.cardMessage(ctx, location)
	if err != nil {
		return fmt.Errorf("cannot read the card before closing: %w", err)
	}
	source := message.Blocks.BlockSet
	if len(source) == 0 {
		source = []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, message.Text, false, true), nil, nil)}
	}
	original, err := cardContent(source)
	if err != nil {
		return fmt.Errorf("cannot retain the card content (%s): %w", summarizeCard(source), err)
	}
	blocks, err := rebuildClosedCard(source, state)
	if err != nil {
		return fmt.Errorf("cannot rebuild the card (%s): %w", summarizeCard(source), err)
	}
	if _, _, _, err := p.api.UpdateMessageContext(ctx, location.ChannelID, location.TS,
		slack.MsgOptionText(prCardFallback(PRCard{Text: unescaper.Replace(message.Text), State: state}), false),
		slack.MsgOptionBlocks(blocks...),
	); err != nil {
		return fmt.Errorf("cannot close the card in slack (%s): %w", cardValidationDetails(err, source, blocks), err)
	}
	updated, err := p.cardMessage(ctx, location)
	if err != nil {
		return fmt.Errorf("cannot verify the closed card: %w", err)
	}
	retained, err := cardContent(updated.Blocks.BlockSet)
	if err != nil {
		return fmt.Errorf("cannot verify the retained card content: %w", err)
	}
	foundState := false
	for _, block := range updated.Blocks.BlockSet {
		switch b := block.(type) {
		case *slack.ActionBlock:
			return fmt.Errorf("card readback still contains actions")
		case *slack.SectionBlock:
			if b.Accessory != nil && b.Accessory.ButtonElement != nil {
				return fmt.Errorf("card readback still contains a button")
			}
		case *slack.ContextBlock:
			for _, element := range b.ContextElements.Elements {
				if text, ok := element.(*slack.TextBlockObject); ok && unescaper.Replace(text.Text) == state {
					foundState = true
				}
			}
		}
	}
	if !foundState || retained != original || utf8.RuneCountInString(updated.Text) > 4000 {
		return fmt.Errorf("card readback does not confirm the final state and complete retained text")
	}
	return nil
}

func cardContent(blocks []slack.Block) (string, error) {
	var text strings.Builder
	for i, block := range blocks {
		switch b := block.(type) {
		case *slack.ActionBlock, *slack.DividerBlock:
		case *slack.SectionBlock:
			if b.Accessory != nil && b.Accessory.ButtonElement == nil {
				return "", fmt.Errorf("unsupported accessory at /blocks/%d/accessory", i)
			}
			if b.Text != nil {
				text.WriteString(b.Text.Text)
			}
			for j, field := range b.Fields {
				if field == nil {
					return "", fmt.Errorf("missing text at /blocks/%d/fields/%d", i, j)
				}
				text.WriteString(field.Text)
			}
		case *slack.ContextBlock:
			if b.BlockID == "card-closed" || b.BlockID == "pr-state" {
				continue
			}
			for j, element := range b.ContextElements.Elements {
				t, ok := element.(*slack.TextBlockObject)
				if !ok || t == nil {
					return "", fmt.Errorf("unsupported context element at /blocks/%d/elements/%d", i, j)
				}
				text.WriteString(t.Text)
			}
		case *slack.HeaderBlock:
			if b.Text == nil {
				return "", fmt.Errorf("missing header text at /blocks/%d/text", i)
			}
			text.WriteString(b.Text.Text)
		default:
			return "", fmt.Errorf("unsupported retained block at /blocks/%d", i)
		}
	}
	return text.String(), nil
}

func rebuildClosedCard(source []slack.Block, state string) ([]slack.Block, error) {
	var blocks []slack.Block
	for i, block := range source {
		var texts []*slack.TextBlockObject
		switch b := block.(type) {
		case *slack.ActionBlock:
			continue
		case *slack.DividerBlock:
			blocks = append(blocks, slack.NewDividerBlock())
			continue
		case *slack.SectionBlock:
			if b.Text != nil {
				texts = append(texts, b.Text)
			}
			texts = append(texts, b.Fields...)
		case *slack.ContextBlock:
			if b.BlockID == "card-closed" || b.BlockID == "pr-state" {
				continue
			}
			for _, element := range b.ContextElements.Elements {
				if text, ok := element.(*slack.TextBlockObject); ok {
					texts = append(texts, text)
				} else {
					return nil, fmt.Errorf("unsupported context element at /blocks/%d", i)
				}
			}
		case *slack.HeaderBlock:
			texts = append(texts, b.Text)
		default:
			return nil, fmt.Errorf("unsupported retained block at /blocks/%d", i)
		}
		for _, text := range texts {
			parts, err := cardTextParts(text)
			if err != nil {
				return nil, fmt.Errorf("invalid retained text at /blocks/%d: %w", i, err)
			}
			for _, part := range parts {
				blocks = append(blocks, slack.NewSectionBlock(part, nil, nil))
			}
		}
	}
	if len(blocks) >= maxBlocks {
		return nil, fmt.Errorf("complete retained content needs %d blocks plus its final state; Slack permits %d", len(blocks), maxBlocks)
	}
	return append(blocks, slack.NewContextBlock("card-closed", slack.NewTextBlockObject(slack.PlainTextType, state, false, false))), nil
}

func cardTextParts(text *slack.TextBlockObject) ([]*slack.TextBlockObject, error) {
	if text == nil || (text.Type != slack.MarkdownType && text.Type != slack.PlainTextType) {
		return nil, fmt.Errorf("unsupported text object type")
	}
	var parts []*slack.TextBlockObject
	var chunk strings.Builder
	units := 0
	remaining := text.Text
	for remaining != "" {
		_, end := utf8.DecodeRuneInString(remaining)
		if text.Type == slack.MarkdownType && remaining[0] == '<' {
			if close := strings.IndexByte(remaining, '>'); close >= 0 {
				end = close + 1
			}
		}
		for _, entity := range []string{"&amp;", "&lt;", "&gt;"} {
			if strings.HasPrefix(remaining, entity) {
				end = len(entity)
				break
			}
		}
		piece := remaining[:end]
		size := len(utf16.Encode([]rune(piece)))
		if size > 3000 {
			return nil, fmt.Errorf("an indivisible Slack text token needs %d UTF-16 units; limit is 3000", size)
		}
		if units+size > 3000 {
			parts = append(parts, slack.NewTextBlockObject(text.Type, chunk.String(), false, text.Type == slack.MarkdownType))
			chunk.Reset()
			units = 0
		}
		chunk.WriteString(piece)
		units += size
		remaining = remaining[end:]
	}
	if chunk.Len() > 0 {
		parts = append(parts, slack.NewTextBlockObject(text.Type, chunk.String(), false, text.Type == slack.MarkdownType))
	}
	if text.Type == slack.PlainTextType {
		for _, part := range parts {
			part.Emoji = text.Emoji
		}
	}
	return parts, nil
}

func (p *Poster) cardMessage(ctx context.Context, location CardLocation) (slack.Message, error) {
	var messages []slack.Message
	if location.ThreadTS != "" && location.ThreadTS != location.TS {
		found, _, _, err := p.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
			ChannelID: location.ChannelID, Timestamp: location.ThreadTS, Latest: location.TS, Oldest: location.TS, Inclusive: true, Limit: 2,
		})
		if err != nil {
			return slack.Message{}, fmt.Errorf("cannot read the card reply: %w", err)
		}
		messages = found
	} else {
		found, err := p.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
			ChannelID: location.ChannelID, Latest: location.TS, Oldest: location.TS, Inclusive: true, Limit: 1,
		})
		if err != nil {
			return slack.Message{}, fmt.Errorf("cannot read the card message: %w", err)
		}
		messages = found.Messages
	}
	for _, message := range messages {
		if message.Timestamp == location.TS {
			return message, nil
		}
	}
	return slack.Message{}, fmt.Errorf("cannot find the stored card timestamp: %w", errNoMessage)
}
