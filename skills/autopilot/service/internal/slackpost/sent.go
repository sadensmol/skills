package slackpost

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/slack-go/slack"
)

const (
	// threadLookback is how old a thread may be for its new replies to be found.
	threadLookback = 7 * 24 * time.Hour
	historyPage    = 200
)

// personSubtypes are the subtypes of a message that a person wrote.
var personSubtypes = []string{"", "file_share", "me_message", "thread_broadcast"}

// SentMessage is a message that a person sent.
type SentMessage struct {
	Message
	TS string
	// ThreadTS is empty for a top-level message.
	ThreadTS string
	// Seen is true when the message has the reaction that the service adds first to each message it takes in.
	Seen bool
}

// SentSince lists the messages that people sent in a channel and in its threads since a time, oldest first.
func (p *Poster) SentSince(ctx context.Context, channelID string, since time.Time) ([]SentMessage, error) {
	var out []SentMessage
	var threads []string
	keep := func(m slack.Message, threadTS string) {
		if !slices.Contains(personSubtypes, m.SubType) || m.BotID != "" || m.User == "" || timeOf(m.Timestamp).Before(since) {
			return
		}
		out = append(out, SentMessage{
			Message: sent(m), TS: m.Timestamp, ThreadTS: threadTS,
			Seen: slices.ContainsFunc(m.Reactions, func(r slack.ItemReaction) bool { return r.Name == ReactionSeen }),
		})
	}
	for cursor := ""; ; {
		resp, err := p.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
			ChannelID: channelID, Oldest: stamp(since.Add(-threadLookback)), Limit: historyPage, Cursor: cursor,
		})
		if err != nil {
			return nil, fmt.Errorf("cannot read the history of slack channel %s: %w", channelID, err)
		}
		for _, m := range resp.Messages {
			keep(m, "")
			if m.ReplyCount > 0 && !timeOf(m.LatestReply).Before(since) {
				threads = append(threads, m.Timestamp)
			}
		}
		if cursor = resp.ResponseMetaData.NextCursor; !resp.HasMore || cursor == "" {
			break
		}
	}
	for _, thread := range threads {
		for cursor := ""; ; {
			replies, more, next, err := p.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
				ChannelID: channelID, Timestamp: thread, Oldest: stamp(since), Limit: historyPage, Cursor: cursor,
			})
			if err != nil {
				return nil, fmt.Errorf("cannot read thread %s of slack channel %s: %w", thread, channelID, err)
			}
			for _, m := range replies {
				// slack answers with the first message of the thread too
				if m.Timestamp != thread {
					keep(m, thread)
				}
			}
			if cursor = next; !more || cursor == "" {
				break
			}
		}
	}
	slices.SortStableFunc(out, func(a, b SentMessage) int { return cmp.Compare(a.TS, b.TS) })
	// a reply that is also sent to the channel is in the history and in its thread
	return slices.CompactFunc(out, func(a, b SentMessage) bool { return a.TS == b.TS }), nil
}

func stamp(t time.Time) string {
	return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000)
}

// timeOf is the zero time for a timestamp that is not one.
func timeOf(ts string) time.Time {
	seconds, err := strconv.ParseFloat(ts, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMicro(int64(seconds * 1e6))
}
