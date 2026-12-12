package socket

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

var historyThreadTS = regexp.MustCompile(`^\d{10}\.\d{6}$`)

func NewChannelHistoryHandler(poster *slackpost.Poster, registry config.Registry) HandlerFunc {
	return func(ctx context.Context, req Request) Response {
		project := strings.TrimPrefix(req.Key, "#")
		if _, ok := registry.Project(project); !ok {
			return Response{Code: CodeError, Error: fmt.Sprintf("project %q is not served", project)}
		}
		if req.Limit == 0 {
			req.Limit = 100
		}
		if req.Limit < 1 || req.Limit > 200 || (req.ThreadTS != "" && !historyThreadTS.MatchString(req.ThreadTS)) {
			return Response{Code: CodeError, Error: "invalid history limit or thread timestamp"}
		}
		channels, err := poster.Channels(ctx)
		if err != nil {
			return Response{Code: CodeError, Error: err.Error()}
		}
		for _, c := range channels {
			if c.Name != project || !c.IsMember {
				continue
			}
			page, err := poster.History(ctx, slackpost.HistoryParams{ChannelID: c.ID, Limit: req.Limit, Cursor: req.Cursor, ThreadTS: req.ThreadTS})
			if err != nil {
				return Response{Code: CodeError, Error: err.Error()}
			}
			body, err := json.Marshal(page)
			if err != nil {
				return Response{Code: CodeError, Error: fmt.Sprintf("cannot encode channel history: %v", err)}
			}
			return Response{Output: string(body)}
		}
		return Response{Code: CodeError, Error: fmt.Sprintf("bot is not a member of #%s", project)}
	}
}
