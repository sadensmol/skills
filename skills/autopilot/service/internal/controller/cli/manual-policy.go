package cli

import (
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/sadensmol/autopilot/internal/controller/socket"
)

func manualPolicySpec() verbSpec {
	return verbSpec{
		usage: "autopilot manual-policy-refresh <KEY> --repo <repo> --sha <HEAD> --reason <owner-action reason> [--owner-ask <ID> --qa-proposal <run-relative report> --corrections <run-relative JSON>] [--receipt <digest>]",
		valueFlags: []string{"repo", "sha", "reason", "receipt", "owner-ask", "qa-proposal", "corrections"},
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
			if len(flags["owner-ask"]) != 0 || len(flags["qa-proposal"]) != 0 || len(flags["corrections"]) != 0 {
				if err := required(flags, "owner-ask", "qa-proposal", "corrections"); err != nil { return socket.Request{}, err }
				id, err := strconv.ParseInt(flags["owner-ask"][0], 10, 64)
				if err != nil || id <= 0 { return socket.Request{}, errArgs }
				req.ID, req.QAAudit, req.File = id, flags["qa-proposal"][0], flags["corrections"][0]
			}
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
