package cli

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/sadensmol/autopilot/internal/controller/socket"
)

func proofMigrationSpec(verb string) verbSpec {
	flags := []string{"repo", "receipt"}
	switch verb {
	case socket.VerbProofMigrationReserve:
		flags = []string{"repo", "receipt", "authorization", "qa-audit", "reviewer-audit"}
	case socket.VerbProofMigrationAccept:
		flags = []string{"repo", "generation", "sha", "proposal", "qa-audit", "reviewer-audit"}
	case socket.VerbProofMigrationReview:
		flags = []string{"repo", "generation", "review", "verdict"}
	}
	var usage strings.Builder
	fmt.Fprintf(&usage, "autopilot %s <KEY>", verb)
	for _, flag := range flags { fmt.Fprintf(&usage, " --%s <%s>", flag, flag) }
	return verbSpec{
		usage: usage.String(),
		valueFlags: flags,
		build: func(pos []string, values map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || !regexp.MustCompile(`^[A-Za-z]+-[0-9]+$`).MatchString(pos[0]) {
				return socket.Request{}, errArgs
			}
			if err := required(values, flags...); err != nil {
				return socket.Request{}, err
			}
			req := socket.Request{Verb: verb, Key: pos[0], Repo: values["repo"][0]}
			for name, items := range values {
				if (name == "receipt" || name == "generation") && !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(items[0]) { return socket.Request{}, errArgs }
				if name == "sha" && !regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`).MatchString(items[0]) { return socket.Request{}, errArgs }
				switch name {
				case "receipt":
					req.Receipt = items[0]
				case "generation":
					req.Generation = items[0]
				case "sha":
					req.SHA = items[0]
				case "authorization":
					req.Authorization = items[0]
				case "proposal":
					req.File = items[0]
				case "qa-audit":
					req.QAAudit = items[0]
				case "reviewer-audit":
					req.ReviewerAudit = items[0]
				case "review":
					req.Review = items[0]
				case "verdict":
					if items[0] != "PASS" && items[0] != "FAIL" {
						return socket.Request{}, errArgs
					}
					req.Verdict = items[0]
				}
			}
			return req, nil
		},
	}
}
