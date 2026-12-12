package cli

import (
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/sadensmol/autopilot/internal/controller/socket"
)

func bugCorrectionSpec() verbSpec {
	return verbSpec{usage: "autopilot bug-correct <KEY> --bug <number> --message <Slack URL> --reason <reason> [--receipt <digest>]",
		valueFlags: []string{"bug", "message", "reason", "receipt"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" { return socket.Request{}, errArgs }
			if err := required(flags, "bug", "message", "reason"); err != nil { return socket.Request{}, err }
			number, err := strconv.ParseInt(flags["bug"][0], 10, 64)
			if err != nil || number < 1 || strings.TrimSpace(flags["reason"][0]) == "" { return socket.Request{}, errArgs }
			req := socket.Request{Verb: socket.VerbBugCorrect, Key: pos[0], ID: number, URL: flags["message"][0], Text: flags["reason"][0]}
			if len(flags["receipt"]) != 0 {
				if err := required(flags, "receipt"); err != nil { return socket.Request{}, err }
				if raw, err := hex.DecodeString(flags["receipt"][0]); err != nil || len(raw) != 32 { return socket.Request{}, errArgs }
				req.Body = flags["receipt"][0]
			}
			return req, nil
		},
	}
}
