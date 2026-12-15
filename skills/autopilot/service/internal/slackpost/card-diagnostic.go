package slackpost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/slack-go/slack"
)

type cardTextDiagnostic struct {
	Type string `json:"type"`
	Runes int `json:"runes"`
	Bytes int `json:"utf8_bytes"`
	Units int `json:"utf16_units"`
	EmojiPresent bool `json:"emoji_present"`
	Verbatim bool `json:"verbatim"`
}

type cardBlockDiagnostic struct {
	Type string `json:"type"`
	Text *cardTextDiagnostic `json:"text,omitempty"`
	Fields []cardTextDiagnostic `json:"fields,omitempty"`
	Elements []cardTextDiagnostic `json:"elements,omitempty"`
	Accessory bool `json:"accessory,omitempty"`
}

type cardDiagnostic struct {
	Count int `json:"block_count"`
	Runes int `json:"text_runes"`
	Units int `json:"text_utf16_units"`
	JSONBytes int `json:"blocks_json_bytes"`
	Blocks []cardBlockDiagnostic `json:"blocks"`
}

func diagnosticText(text *slack.TextBlockObject) *cardTextDiagnostic {
	if text == nil {
		return nil
	}
	kind := "unsupported"
	if text.Type == slack.MarkdownType || text.Type == slack.PlainTextType {
		kind = text.Type
	}
	return &cardTextDiagnostic{Type: kind, Runes: utf8.RuneCountInString(text.Text), Bytes: len(text.Text),
		Units: len(utf16.Encode([]rune(text.Text))), EmojiPresent: text.Emoji != nil, Verbatim: text.Verbatim}
}

func summarizeCard(blocks []slack.Block) string {
	summary := cardDiagnostic{Count: len(blocks)}
	for _, block := range blocks {
		item := cardBlockDiagnostic{Type: "unsupported"}
		if block == nil {
			summary.Blocks = append(summary.Blocks, item)
			continue
		}
		switch block.BlockType() {
		case slack.MBTRichText, slack.MBTImage, slack.MBTFile, slack.MBTInput, slack.MBTVideo, slack.MBTMarkdown, slack.MBTTable:
			item.Type = string(block.BlockType())
		}
		switch b := block.(type) {
		case *slack.SectionBlock:
			item.Type = "section"
			item.Text = diagnosticText(b.Text)
			item.Accessory = b.Accessory != nil
			for _, field := range b.Fields {
				if text := diagnosticText(field); text != nil {
					item.Fields = append(item.Fields, *text)
				}
			}
		case *slack.ContextBlock:
			item.Type = "context"
			for _, element := range b.ContextElements.Elements {
				if text, ok := element.(*slack.TextBlockObject); ok {
					if diagnostic := diagnosticText(text); diagnostic != nil {
						item.Elements = append(item.Elements, *diagnostic)
					}
				}
			}
		case *slack.HeaderBlock:
			item.Type = "header"
			item.Text = diagnosticText(b.Text)
		case *slack.DividerBlock:
			item.Type = "divider"
		case *slack.ActionBlock:
			item.Type = "actions"
		}
		if item.Text != nil {
			summary.Runes += item.Text.Runes
			summary.Units += item.Text.Units
		}
		for _, text := range append(item.Fields, item.Elements...) {
			summary.Runes += text.Runes
			summary.Units += text.Units
		}
		summary.Blocks = append(summary.Blocks, item)
	}
	serialized, marshalErr := json.Marshal(blocks)
	if marshalErr != nil {
		summary.JSONBytes = -1
	} else {
		summary.JSONBytes = len(serialized)
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return `{"summary_error":true}`
	}
	return string(encoded)
}

var cardValidationPointer = regexp.MustCompile(`json-pointer:(/blocks/[0-9]+(?:/(?:[0-9]+|text|fields|elements|accessory|emoji|verbatim|block_id|type))*)(?:\]|\s|$)`)

func cardValidationDetails(err error, source, outgoing []slack.Block) string {
	var response slack.SlackErrorResponse
	var messages []string
	if errors.As(err, &response) {
		messages = append(messages, response.ResponseMetadata.Messages...)
		for _, detail := range response.Errors {
			if detail.Message != nil {
				messages = append(messages, *detail.Message)
			}
		}
	}
	var paths []string
	for _, message := range messages {
		for _, match := range cardValidationPointer.FindAllStringSubmatch(message, 8-len(paths)) {
			paths = append(paths, match[1])
		}
		if len(paths) == 8 {
			break
		}
	}
	encoded, encodeErr := json.Marshal(paths)
	if encodeErr != nil {
		encoded = []byte("[]")
	}
	return fmt.Sprintf("source=%s outgoing=%s metadata_messages=%d validation_paths=%s", summarizeCard(source), summarizeCard(outgoing), len(messages), encoded)
}

func (p *Poster) CardSummary(ctx context.Context, location CardLocation) (string, error) {
	message, err := p.cardMessage(ctx, location)
	if err != nil {
		return "", fmt.Errorf("cannot inspect the stored card: %w", err)
	}
	summary := summarizeCard(message.Blocks.BlockSet)
	source := message.Blocks.BlockSet
	if len(source) == 0 {
		source = []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, message.Text, false, true), nil, nil)}
	}
	if _, err := cardContent(source); err != nil {
		return fmt.Sprintf("source=%s retain_error=%s", summary, err), nil
	}
	blocks, err := rebuildClosedCard(source, "Run ended.")
	if err != nil {
		return fmt.Sprintf("source=%s rebuild_error=%s", summary, err), nil
	}
	return fmt.Sprintf("source=%s rebuilt=%s", summary, summarizeCard(blocks)), nil
}
