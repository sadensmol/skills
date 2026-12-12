package cli

import (
	"encoding/hex"
	"strings"

	"github.com/sadensmol/autopilot/internal/controller/socket"
)

func manualPolicySpec() verbSpec {
	return verbSpec{
		usage: "autopilot manual-policy-refresh <KEY> --repo <repo> --sha <HEAD> --reason <owner-action reason> [--receipt <digest>]",
		valueFlags: []string{"repo", "sha", "reason", "receipt"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
				return socket.Request{}, errArgs
			}
			if err := required(flags, "repo", "sha", "reason"); err != nil {
				return socket.Request{}, err
			}
			if strings.TrimSpace(flags["reason"][0]) == "" {
				return socket.Request{}, errArgs
			}
			req := socket.Request{Verb: socket.VerbManualPolicyRefresh, Key: pos[0], Repo: flags["repo"][0], SHA: flags["sha"][0], Text: flags["reason"][0]}
			if len(flags["receipt"]) != 0 {
				if err := required(flags, "receipt"); err != nil {
					return socket.Request{}, err
				}
				if receipt, err := hex.DecodeString(flags["receipt"][0]); err != nil || len(receipt) != 32 {
					return socket.Request{}, errArgs
				}
				req.Body = flags["receipt"][0]
			}
			return req, nil
		},
	}
}
