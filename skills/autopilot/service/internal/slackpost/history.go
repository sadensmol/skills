package slackpost

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/slack-go/slack"
)

type HistoryPage struct {
	ChannelID string `json:"channel_id"`
	Messages []HistoryMessage `json:"messages"`
	NextCursor string `json:"next_cursor"`
	HasMore bool `json:"has_more"`
}

type HistoryMessage struct {
	TS string `json:"ts"`
	ThreadTS string `json:"thread_ts,omitempty"`
	UserID string `json:"user_id"`
	Text string `json:"text"`
	ReplyCount int `json:"reply_count,omitempty"`
	LatestReply string `json:"latest_reply,omitempty"`
	Files []HistoryFile `json:"files"`
}

type HistoryFile struct {
	ID string `json:"id"`
	Name string `json:"name"`
	Mimetype string `json:"mimetype"`
	Audio bool `json:"audio"`
}

type HistoryParams struct {
	ChannelID string
	Limit int
	Cursor string
	ThreadTS string
}

func (p *Poster) History(ctx context.Context, d HistoryParams) (HistoryPage, error) {
	out := HistoryPage{ChannelID: d.ChannelID, Messages: []HistoryMessage{}}
	var messages []slack.Message
	if d.ThreadTS != "" {
		var err error
		messages, out.HasMore, out.NextCursor, err = p.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
			ChannelID: d.ChannelID, Timestamp: d.ThreadTS, Limit: d.Limit, Cursor: d.Cursor,
		})
		if err != nil {
			return HistoryPage{}, fmt.Errorf("cannot read slack thread history: %w", err)
		}
	} else {
		resp, err := p.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
			ChannelID: d.ChannelID, Limit: d.Limit, Cursor: d.Cursor,
		})
		if err != nil {
			return HistoryPage{}, fmt.Errorf("cannot read slack channel history: %w", err)
		}
		messages, out.HasMore, out.NextCursor = resp.Messages, resp.HasMore, resp.ResponseMetaData.NextCursor
	}
	for _, m := range messages {
		if m.User == "" || m.BotID != "" || !slices.Contains([]string{"", "file_share", "me_message", "thread_broadcast"}, m.SubType) {
			continue
		}
		out.Messages = append(out.Messages, historyMessage(m).toHistory())
	}
	return out, nil
}

type historyMessage slack.Message

func (m historyMessage) toHistory() HistoryMessage {
	out := HistoryMessage{
		TS: m.Timestamp, ThreadTS: m.ThreadTimestamp, UserID: m.User, Text: m.Text,
		ReplyCount: m.ReplyCount, LatestReply: m.LatestReply, Files: []HistoryFile{},
	}
	for _, f := range m.Files {
		out.Files = append(out.Files, historyFile(f).toHistory())
	}
	return out
}

type historyFile slack.File

func (f historyFile) toHistory() HistoryFile {
	return HistoryFile{ID: f.ID, Name: f.Name, Mimetype: f.Mimetype, Audio: strings.HasPrefix(f.Mimetype, "audio/")}
}
