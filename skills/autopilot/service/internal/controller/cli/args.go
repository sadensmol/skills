package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/controller/socket"
)

type verbSpec struct {
	usage      string
	valueFlags []string
	boolFlags  []string
	// build turns positional arguments and flag values into a request
	build func(pos []string, flags map[string][]string) (socket.Request, error)
}

var errArgs = errors.New("wrong arguments")

var historyThreadTS = regexp.MustCompile(`^\d{10}\.\d{6}$`)

func exactly(n int) func(pos []string) error {
	return func(pos []string) error {
		if len(pos) != n {
			return errArgs
		}
		return nil
	}
}

func required(flags map[string][]string, names ...string) error {
	for _, n := range names {
		if len(flags[n]) != 1 || flags[n][0] == "" {
			return errArgs
		}
	}
	return nil
}

var specs = map[string]verbSpec{
	socket.VerbProofMigrationState: proofMigrationSpec(socket.VerbProofMigrationState),
	socket.VerbProofMigrationReserve: proofMigrationSpec(socket.VerbProofMigrationReserve),
	socket.VerbProofMigrationAccept: proofMigrationSpec(socket.VerbProofMigrationAccept),
	socket.VerbProofMigrationReview: proofMigrationSpec(socket.VerbProofMigrationReview),
	socket.VerbFixtureReplace: {
		usage: "autopilot fixture-replace <KEY> --repo <repo> --receipt <rejected receipt> --review <run-relative full review.md>",
		valueFlags: []string{"repo", "receipt", "review"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 { return socket.Request{}, errArgs }
			if err := required(flags, "repo", "receipt", "review"); err != nil { return socket.Request{}, err }
			return socket.Request{Verb:socket.VerbFixtureReplace, Key:pos[0], Repo:flags["repo"][0], Receipt:flags["receipt"][0], Review:flags["review"][0]}, nil
		},
	},
	socket.VerbFixturePrepare: {
		usage: "autopilot fixture-prepare <KEY> --repo <repo> --generation <service generation ID>",
		valueFlags: []string{"repo", "generation"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 { return socket.Request{}, errArgs }
			if err := required(flags, "repo", "generation"); err != nil { return socket.Request{}, err }
			return socket.Request{Verb:socket.VerbFixturePrepare, Key:pos[0], Repo:flags["repo"][0], Generation:flags["generation"][0]}, nil
		},
	},
	socket.VerbFixtureReview: {
		usage: "autopilot fixture-review <KEY> --repo <repo> --generation <service generation ID> --review <run-relative full review.md> --verdict <PASS|FAIL>",
		valueFlags: []string{"repo", "generation", "review", "verdict"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 { return socket.Request{}, errArgs }
			if err := required(flags, "repo", "generation", "review", "verdict"); err != nil { return socket.Request{}, err }
			if flags["verdict"][0] != "PASS" && flags["verdict"][0] != "FAIL" { return socket.Request{}, errArgs }
			return socket.Request{Verb:socket.VerbFixtureReview, Key:pos[0], Repo:flags["repo"][0], Generation:flags["generation"][0], Review:flags["review"][0], Verdict:flags["verdict"][0]}, nil
		},
	},
	socket.VerbFixtureAccept: {
		usage: "autopilot fixture-accept <KEY> --repo <repo> --sha <head> --before <default-branch SHA> --qa-audit <run-relative report.json> --reviewer-audit <run-relative report.json> [--generation <service generation ID>]",
		valueFlags: []string{"repo", "sha", "before", "qa-audit", "reviewer-audit", "generation"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 { return socket.Request{}, errArgs }
			if err := required(flags, "repo", "sha", "before", "qa-audit", "reviewer-audit"); err != nil { return socket.Request{}, err }
			req := socket.Request{Verb: socket.VerbFixtureAccept, Key: pos[0], Repo: flags["repo"][0], SHA: flags["sha"][0], Before: flags["before"][0], QAAudit: flags["qa-audit"][0], ReviewerAudit: flags["reviewer-audit"][0]}
			if len(flags["generation"]) > 0 {
				if err := required(flags, "generation"); err != nil { return socket.Request{}, err }
				req.Generation = flags["generation"][0]
			}
			return req, nil
		},
	},
	socket.VerbCardsReconcile: {
		usage: "autopilot cards-reconcile <KEY> [--diagnose]",
		boolFlags: []string{"diagnose"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || !regexp.MustCompile(`^[A-Za-z]+-[0-9]+$`).MatchString(pos[0]) {
				return socket.Request{}, errArgs
			}
			req := socket.Request{Verb: socket.VerbCardsReconcile, Key: pos[0]}
			if len(flags["diagnose"]) > 0 {
				req.Text = "diagnose"
			}
			return req, nil
		},
	},
	socket.VerbBugCorrect: bugCorrectionSpec(),
	socket.VerbMerge: repoSHASpec(socket.VerbMerge),
	socket.VerbLocalReviewAdopt: {
		usage: "autopilot local-review-adopt <KEY> --repo <repo> --binding <binding.json> --result <result.json> --exit-code 0 --reason <owner authorization>",
		valueFlags: []string{"repo", "binding", "result", "exit-code", "reason"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 { return socket.Request{}, errArgs }
			if err := required(flags, "repo", "binding", "result", "exit-code", "reason"); err != nil { return socket.Request{}, err }
			code, err := strconv.Atoi(flags["exit-code"][0])
			if err != nil || code != 0 || strings.TrimSpace(flags["reason"][0]) == "" { return socket.Request{}, errArgs }
			return socket.Request{Verb: socket.VerbLocalReviewAdopt, Key: pos[0], Repo: flags["repo"][0], File: flags["binding"][0], Body: flags["result"][0], Text: flags["reason"][0], ExitCode: &code}, nil
		},
	},
	socket.VerbLocalReviewApprove: {
		usage:      "autopilot local-review-approve <KEY> --repo <repo> --sha <local HEAD> --message-ts <owner's Slack reply ts>",
		valueFlags: []string{"repo", "sha", "message-ts"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 {
				return socket.Request{}, errArgs
			}
			if err := required(flags, "repo", "sha", "message-ts"); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbLocalReviewApprove, Key: pos[0], Repo: flags["repo"][0], SHA: flags["sha"][0], ThreadTS: flags["message-ts"][0]}, nil
		},
	},
	socket.VerbLocalReviewStatus: reviewSpec(socket.VerbLocalReviewStatus),
	socket.VerbLocalReviewStop: reviewSpec(socket.VerbLocalReviewStop),
	socket.VerbLocalReviewCheck: repoSHASpec(socket.VerbLocalReviewCheck),
	socket.VerbLocalReview: {
		usage: "autopilot local-review <KEY> --repo <repo> --file <repo-relative document> --sha <local HEAD>",
		valueFlags: []string{"repo", "file", "sha"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 { return socket.Request{}, errArgs }
			if err := required(flags, "repo", "file", "sha"); err != nil { return socket.Request{}, err }
			return socket.Request{Verb: socket.VerbLocalReview, Key: pos[0], Repo: flags["repo"][0], File: flags["file"][0], SHA: flags["sha"][0]}, nil
		},
	},
	socket.VerbManualPolicyRefresh: manualPolicySpec(),
	socket.VerbPostDeploy: {
		usage: "autopilot post-deploy",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			return socket.Request{Verb: socket.VerbPostDeploy}, exactly(0)(pos)
		},
	},
	socket.VerbPostDeployDone: {
		usage: "autopilot post-deploy-done <handoff id>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || len(pos[0]) != 64 || strings.IndexFunc(pos[0], func(r rune) bool { return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') }) >= 0 { return socket.Request{}, errArgs }
			return socket.Request{Verb: socket.VerbPostDeployDone, Key: pos[0]}, nil
		},
	},
	socket.VerbPRReview: reviewSpec(socket.VerbPRReview),
	socket.VerbPRReviewStatus: reviewSpec(socket.VerbPRReviewStatus),
	socket.VerbPRTest: {
		usage: "autopilot pr-test <KEY> --repo <repo>",
		valueFlags: []string{"repo"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
				return socket.Request{}, errArgs
			}
			if err := required(flags, "repo"); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbPRTest, Key: pos[0], Repo: flags["repo"][0]}, nil
		},
	},
	socket.VerbTestStop: {
		usage: "autopilot test-stop",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			return socket.Request{Verb: socket.VerbTestStop}, exactly(0)(pos)
		},
	},
	socket.VerbChannelHistory: {
		usage: "autopilot channel-history <project> [--limit <1-200>] [--cursor <cursor>] [--thread <ts>]",
		valueFlags: []string{"limit", "cursor", "thread"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
				return socket.Request{}, errArgs
			}
			req := socket.Request{Verb: socket.VerbChannelHistory, Key: strings.TrimPrefix(pos[0], "#")}
			for _, name := range []string{"limit", "cursor", "thread"} {
				if len(flags[name]) > 0 {
					if err := required(flags, name); err != nil {
						return socket.Request{}, err
					}
				}
			}
			if len(flags["limit"]) == 1 {
				limit, err := strconv.Atoi(flags["limit"][0])
				if err != nil || limit < 1 || limit > 200 {
					return socket.Request{}, fmt.Errorf("--limit must be between 1 and 200: %w", errArgs)
				}
				req.Limit = limit
			}
			if len(flags["cursor"]) == 1 {
				req.Cursor = flags["cursor"][0]
			}
			if len(flags["thread"]) == 1 {
				if !historyThreadTS.MatchString(flags["thread"][0]) {
					return socket.Request{}, fmt.Errorf("--thread needs a Slack timestamp: %w", errArgs)
				}
				req.ThreadTS = flags["thread"][0]
			}
			return req, nil
		},
	},
	socket.VerbInbox: {
		usage:      "autopilot inbox wait [--run <KEY>]",
		valueFlags: []string{"run"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || pos[0] != "wait" || len(flags["run"]) > 1 {
				return socket.Request{}, errArgs
			}
			req := socket.Request{Verb: socket.VerbInbox}
			if len(flags["run"]) == 1 {
				if flags["run"][0] == "" {
					return socket.Request{}, errArgs
				}
				req.Key = flags["run"][0]
			}
			return req, nil
		},
	},
	socket.VerbFault: {
		usage: `autopilot fault <KEY> "<what fails>; proof: <the evidence>; fix: <your suggested fix>"`,
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbFault, Key: pos[0], Text: pos[1]}, nil
		},
	},
	socket.VerbTell: {
		usage: `autopilot tell <KEY> "<what changed>"`,
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbTell, Key: pos[0], Text: pos[1]}, nil
		},
	},
	socket.VerbSwitchHarness: {
		usage:      "autopilot switch-harness <KEY|auto-main> (--to <claude|opencode|antigravity> | --auto) [--provider <p>] [--model <m>] [--phase <p>] [--trigger <t>] [--reason <text>]",
		valueFlags: []string{"to", "provider", "model", "phase", "trigger", "reason"},
		boolFlags:  []string{"auto"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
				return socket.Request{}, errArgs
			}
			auto := len(flags["auto"]) > 0
			to := ""
			if len(flags["to"]) > 0 {
				if err := required(flags, "to"); err != nil {
					return socket.Request{}, err
				}
				to = strings.TrimSpace(flags["to"][0])
			}
			if auto == (to != "") {
				return socket.Request{}, fmt.Errorf("pass either --to or --auto: %w", errArgs)
			}
			req := socket.Request{Verb: socket.VerbSwitchHarness, Key: pos[0], To: to, Auto: auto}
			for _, name := range []string{"provider", "model", "phase", "trigger", "reason"} {
				if len(flags[name]) > 0 {
					if err := required(flags, name); err != nil {
						return socket.Request{}, err
					}
				}
			}
			if len(flags["provider"]) == 1 {
				req.Provider = flags["provider"][0]
			}
			if len(flags["model"]) == 1 {
				req.Model = flags["model"][0]
			}
			if len(flags["phase"]) == 1 {
				req.Phase = flags["phase"][0]
			}
			if len(flags["trigger"]) == 1 {
				req.Trigger = flags["trigger"][0]
			}
			if len(flags["reason"]) == 1 {
				req.Reason = flags["reason"][0]
			}
			return req, nil
		},
	},
	socket.VerbAside: {
		usage:      `autopilot aside <KEY> (--for <duration, 1h to 48h> | --owner) "<why the run cannot finish now>"`,
		valueFlags: []string{"for"},
		boolFlags:  []string{"owner"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			owner := len(flags["owner"]) > 0
			if owner == (len(flags["for"]) > 0) {
				return socket.Request{}, fmt.Errorf("pass either --for or --owner: %w", errArgs)
			}
			req := socket.Request{Verb: socket.VerbAside, Key: pos[0], Text: strings.TrimSpace(pos[1])}
			if req.Text == "" {
				return socket.Request{}, fmt.Errorf("the reason is empty: %w", errArgs)
			}
			if !owner {
				if err := required(flags, "for"); err != nil {
					return socket.Request{}, err
				}
				if _, err := time.ParseDuration(flags["for"][0]); err != nil {
					return socket.Request{}, fmt.Errorf("--for %q is not a duration such as 8h: %w", flags["for"][0], errArgs)
				}
				req.For = flags["for"][0]
			}
			return req, nil
		},
	},
	socket.VerbAsideEnd: {
		usage: "autopilot aside-end <KEY>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbAsideEnd, Key: pos[0]}, nil
		},
	},
	socket.VerbHostWait: {
		usage: `autopilot host-wait <KEY> "<what the host must do>"`,
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbHostWait, Key: pos[0], Text: pos[1]}, nil
		},
	},
	socket.VerbPing: {
		usage: "autopilot ping",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			return socket.Request{Verb: socket.VerbPing}, exactly(0)(pos)
		},
	},
	socket.VerbRuns: {
		usage: "autopilot runs",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			return socket.Request{Verb: socket.VerbRuns}, exactly(0)(pos)
		},
	},
	socket.VerbPost: {
		usage: `autopilot post <KEY> "<note>"`,
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbPost, Key: pos[0], Text: pos[1]}, nil
		},
	},
	socket.VerbStatus: {
		usage: "autopilot status <KEY> <phase>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbStatus, Key: pos[0], Phase: pos[1]}, nil
		},
	},
	socket.VerbAsk: {
		usage:      `autopilot ask <KEY> "<question>" [--option id=label ...] | autopilot ask --wait <id>`,
		valueFlags: []string{"option", "wait"},
		build:      buildAsk,
	},
	socket.VerbRed:     repoSHASpec(socket.VerbRed),
	socket.VerbGate:    repoSHASpec(socket.VerbGate),
	socket.VerbComment: fileSpec(socket.VerbComment),
	socket.VerbManual:  fileSpec(socket.VerbManual),
	socket.VerbSubtask: {
		usage:      `autopilot subtask <KEY> "<title>" --file <md>`,
		valueFlags: []string{"file"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			if strings.TrimSpace(pos[1]) == "" {
				return socket.Request{}, fmt.Errorf("the title is empty: %w", errArgs)
			}
			if err := required(flags, "file"); err != nil {
				return socket.Request{}, err
			}
			body, err := readBody(flags["file"][0])
			if err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbSubtask, Key: pos[0], Text: pos[1], Body: string(body)}, nil
		},
	},
	socket.VerbPR: {
		usage: "autopilot pr <KEY> <url>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbPR, Key: pos[0], URL: pos[1]}, nil
		},
	},
	socket.VerbStackBase: {
		usage:      "autopilot stack-base <KEY> --repo <repo>",
		valueFlags: []string{"repo"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			if err := required(flags, "repo"); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbStackBase, Key: pos[0], Repo: flags["repo"][0]}, nil
		},
	},
	socket.VerbRework: {
		usage: `autopilot rework <KEY> <url> "<what changed>"`,
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(3)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbRework, Key: pos[0], URL: pos[1], Text: pos[2]}, nil
		},
	},
	socket.VerbFix: {
		usage: "autopilot merge-fix <KEY> <url>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbFix, Key: pos[0], URL: pos[1]}, nil
		},
	},
	socket.VerbTestAnswer: testReplySpec(socket.VerbTestAnswer, "answer"),
	socket.VerbTestBug: {
		usage:      `autopilot test-bug <reply id> "<one-line summary>" "<why it is a bug>" [--say "<answer>"]`,
		valueFlags: []string{"say"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			req, err := testReplySpec(socket.VerbTestBug, "one-line summary", "why it is a bug").build(pos, nil)
			if err != nil {
				return socket.Request{}, err
			}
			if says := flags["say"]; len(says) > 0 {
				req.Say = says[len(says)-1]
			}
			return req, nil
		},
	},
	socket.VerbRequestAnswer: testReplySpec(socket.VerbRequestAnswer, "answer or question"),
	socket.VerbRequestIssue: {
		usage:      `autopilot request-issue <reply id> "<issue title>" [--after <KEY> ...] [--more] [--say "<answer>"]`,
		valueFlags: []string{"after", "say"},
		boolFlags:  []string{"more"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			req, err := testReplySpec(socket.VerbRequestIssue, "issue title").build(pos, nil)
			if err != nil {
				return socket.Request{}, err
			}
			for _, key := range flags["after"] {
				if strings.TrimSpace(key) == "" {
					return socket.Request{}, fmt.Errorf("--after needs an issue key: %w", errArgs)
				}
				req.After = append(req.After, strings.TrimSpace(key))
			}
			req.More = len(flags["more"]) > 0
			if says := flags["say"]; len(says) > 0 {
				req.Say = strings.TrimSpace(says[len(says)-1])
			}
			return req, nil
		},
	},
	socket.VerbRequestReopen: {
		usage: "autopilot request-reopen <slack link of a message or a thread reply>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbRequestReopen, URL: pos[0]}, nil
		},
	},
	socket.VerbRequestIssues: {
		usage: `autopilot request-issues <reply id> ["<word>"]`,
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if len(pos) < 1 || len(pos) > 2 {
				return socket.Request{}, errArgs
			}
			id, err := strconv.ParseInt(pos[0], 10, 64)
			if err != nil || id <= 0 {
				return socket.Request{}, fmt.Errorf("the reply id must be a positive number: %w", errArgs)
			}
			req := socket.Request{Verb: socket.VerbRequestIssues, ID: id}
			if len(pos) == 2 {
				req.Text = strings.TrimSpace(pos[1])
			}
			return req, nil
		},
	},
	socket.VerbIssue: {
		usage: "autopilot issue <KEY>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbIssue, Key: pos[0]}, nil
		},
	},
	socket.VerbRequestTest: {
		usage: "autopilot request-test <reply id> [<repo>]",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if len(pos) < 1 || len(pos) > 2 {
				return socket.Request{}, errArgs
			}
			id, err := strconv.ParseInt(pos[0], 10, 64)
			if err != nil || id <= 0 {
				return socket.Request{}, fmt.Errorf("the reply id must be a positive number: %w", errArgs)
			}
			req := socket.Request{Verb: socket.VerbRequestTest, ID: id}
			if len(pos) == 2 {
				req.Repo = strings.TrimSpace(pos[1])
			}
			return req, nil
		},
	},
	socket.VerbRequestTestRetry: {
		usage: "autopilot request-test-retry <original message timestamp> <repo>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			if strings.TrimSpace(pos[1]) == "" {
				return socket.Request{}, fmt.Errorf("retry needs the original repo: %w", errArgs)
			}
			return socket.Request{Verb: socket.VerbRequestTestRetry, ThreadTS: pos[0], Repo: pos[1]}, nil
		},
	},
	socket.VerbCancel: {
		usage: "autopilot cancel <KEY>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbCancel, Key: pos[0]}, nil
		},
	},
	socket.VerbStart: {
		usage: "autopilot start <KEY>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbStart, Key: pos[0]}, nil
		},
	},
	socket.VerbPriority: {
		usage: "autopilot priority <KEY> <urgent|high|medium|low|none>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbPriority, Key: pos[0], Text: pos[1]}, nil
		},
	},
	socket.VerbRelate: {
		usage: "autopilot relate <KEY> <blocked-by|related> <KEY>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(3)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbRelate, Key: pos[0], Text: pos[1], After: []string{pos[2]}}, nil
		},
	},
	socket.VerbWhatsAppGroup: {
		usage: "autopilot whatsapp-group <project>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
				return socket.Request{}, errArgs
			}
			return socket.Request{Verb: socket.VerbWhatsAppGroup, Key: strings.TrimPrefix(pos[0], "#")}, nil
		},
	},
	socket.VerbIssueNew: {
		usage:      `autopilot issue-new <project> "<title>" --file <md> [--related <KEY> ...] [--after <KEY> ...]`,
		valueFlags: []string{"file", "related", "after"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			if strings.TrimSpace(pos[0]) == "" || strings.TrimSpace(pos[1]) == "" {
				return socket.Request{}, fmt.Errorf("the project or the title is empty: %w", errArgs)
			}
			if err := required(flags, "file"); err != nil {
				return socket.Request{}, err
			}
			body, err := readBody(flags["file"][0])
			if err != nil {
				return socket.Request{}, err
			}
			req := socket.Request{Verb: socket.VerbIssueNew, Project: pos[0], Text: pos[1], Body: string(body)}
			for _, name := range []string{"related", "after"} {
				for _, key := range flags[name] {
					if strings.TrimSpace(key) == "" {
						return socket.Request{}, fmt.Errorf("--%s needs an issue key: %w", name, errArgs)
					}
					if name == "related" {
						req.Related = append(req.Related, strings.TrimSpace(key))
					} else {
						req.After = append(req.After, strings.TrimSpace(key))
					}
				}
			}
			return req, nil
		},
	},
	socket.VerbProjectPriority: {
		usage: "autopilot project-priority [<project> <highest|high|normal|low> [--allow-downgrade --reason <nonsecret reason>]]",
		valueFlags: []string{"reason"},
		boolFlags: []string{"allow-downgrade"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) == 0 {
				if len(flags) != 0 { return socket.Request{}, errArgs }
				return socket.Request{Verb: socket.VerbProjectPriority}, nil
			}
			if err := exactly(2)(pos); err != nil {
				return socket.Request{}, err
			}
			req := socket.Request{Verb: socket.VerbProjectPriority, Key: pos[0], Text: pos[1]}
			if len(flags["reason"]) > 0 {
				if err := required(flags, "reason"); err != nil { return socket.Request{}, err }
				req.Reason = strings.TrimSpace(flags["reason"][0])
				if req.Reason == "" || len(req.Reason) > 240 || strings.ContainsAny(req.Reason, "\r\n") { return socket.Request{}, errArgs }
			}
			if len(flags["allow-downgrade"]) > 0 {
				if len(flags["allow-downgrade"]) != 1 || req.Reason == "" { return socket.Request{}, errArgs }
				req.AllowDowngrade = true
			}
			return req, nil
		},
	},
	socket.VerbRestart: {
		usage: "autopilot restart",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			return socket.Request{Verb: socket.VerbRestart}, exactly(0)(pos)
		},
	},
	socket.VerbFinish: {
		usage: "autopilot finish <KEY>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbFinish, Key: pos[0]}, nil
		},
	},
	socket.VerbResume: {
		usage: "autopilot resume <KEY>",
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: socket.VerbResume, Key: pos[0]}, nil
		},
	},
}

func reviewSpec(verb string) verbSpec {
	return verbSpec{
		usage: fmt.Sprintf("autopilot %s <KEY> --repo <repo>", verb),
		valueFlags: []string{"repo"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" { return socket.Request{}, errArgs }
			if err := required(flags, "repo"); err != nil { return socket.Request{}, err }
			return socket.Request{Verb: verb, Key: pos[0], Repo: flags["repo"][0]}, nil
		},
	}
}

func repoSHASpec(verb string) verbSpec {
	return verbSpec{
		usage:      fmt.Sprintf("autopilot %s <KEY> --repo <name> --sha <sha>", verb),
		valueFlags: []string{"repo", "sha"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			if err := required(flags, "repo", "sha"); err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: verb, Key: pos[0], Repo: flags["repo"][0], SHA: flags["sha"][0]}, nil
		},
	}
}

// testReplySpec takes a reply id and one or two texts; the second text goes to Body.
func testReplySpec(verb string, texts ...string) verbSpec {
	var usage strings.Builder
	fmt.Fprintf(&usage, "autopilot %s <reply id>", verb)
	for _, t := range texts {
		fmt.Fprintf(&usage, ` "<%s>"`, t)
	}
	return verbSpec{
		usage: usage.String(),
		build: func(pos []string, _ map[string][]string) (socket.Request, error) {
			if err := exactly(len(texts) + 1)(pos); err != nil {
				return socket.Request{}, err
			}
			id, err := strconv.ParseInt(pos[0], 10, 64)
			if err != nil || id <= 0 {
				return socket.Request{}, fmt.Errorf("the reply id must be a positive number: %w", errArgs)
			}
			for n, t := range texts {
				if strings.TrimSpace(pos[n+1]) == "" {
					return socket.Request{}, fmt.Errorf("the %s is empty: %w", t, errArgs)
				}
			}
			req := socket.Request{Verb: verb, ID: id, Text: pos[1]}
			if len(texts) > 1 {
				req.Body = pos[2]
			}
			return req, nil
		},
	}
}

// fileSpec reads the markdown file in the CLI, so the service needs no access to the caller's folders.
func fileSpec(verb string) verbSpec {
	return verbSpec{
		usage:      fmt.Sprintf("autopilot %s <KEY> --file <md>", verb),
		valueFlags: []string{"file"},
		build: func(pos []string, flags map[string][]string) (socket.Request, error) {
			if err := exactly(1)(pos); err != nil {
				return socket.Request{}, err
			}
			if err := required(flags, "file"); err != nil {
				return socket.Request{}, err
			}
			body, err := readBody(flags["file"][0])
			if err != nil {
				return socket.Request{}, err
			}
			return socket.Request{Verb: verb, Key: pos[0], Body: string(body)}, nil
		},
	}
}

func buildAsk(pos []string, flags map[string][]string) (socket.Request, error) {
	if wait, ok := flags["wait"]; ok {
		if len(wait) != 1 || len(pos) != 0 || len(flags["option"]) != 0 {
			return socket.Request{}, errArgs
		}
		id, err := strconv.ParseInt(wait[0], 10, 64)
		if err != nil || id <= 0 {
			return socket.Request{}, fmt.Errorf("--wait needs a positive ask id: %w", errArgs)
		}
		return socket.Request{Verb: socket.VerbAskWait, ID: id}, nil
	}
	if err := exactly(2)(pos); err != nil {
		return socket.Request{}, err
	}
	var options []socket.Option
	for _, raw := range flags["option"] {
		id, label, ok := strings.Cut(raw, "=")
		if !ok || id == "" || label == "" {
			return socket.Request{}, fmt.Errorf("--option needs id=label, got %q: %w", raw, errArgs)
		}
		options = append(options, socket.Option{ID: id, Label: label})
	}
	return socket.Request{Verb: socket.VerbAsk, Key: pos[0], Text: pos[1], Options: options}, nil
}

// parse splits args into positionals and flags: `--name value` or `--name=value`, in any position.
func parse(spec verbSpec, args []string) ([]string, map[string][]string, error) {
	isValue := func(n string) bool { return contains(spec.valueFlags, n) }
	isBool := func(n string) bool { return contains(spec.boolFlags, n) }
	var pos []string
	flags := map[string][]string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") || arg == "--" {
			pos = append(pos, arg)
			continue
		}
		name, value, hasValue := strings.Cut(arg[2:], "=")
		if isBool(name) && !hasValue {
			flags[name] = append(flags[name], "true")
			continue
		}
		if !isValue(name) {
			return nil, nil, fmt.Errorf("unknown flag --%s: %w", name, errArgs)
		}
		if !hasValue {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("--%s needs a value: %w", name, errArgs)
			}
			i++
			value = args[i]
		}
		flags[name] = append(flags[name], value)
	}
	return pos, flags, nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// readBody reads a regular file of at most socket.MaxBodyBytes; a FIFO or device could never end.
func readBody(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read --file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("--file %s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read --file: %w", err)
	}
	defer f.Close() //nolint:errcheck // a read-only file
	body, err := io.ReadAll(io.LimitReader(f, socket.MaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read --file: %w", err)
	}
	if len(body) > socket.MaxBodyBytes {
		return nil, fmt.Errorf("--file %s is larger than %d bytes", path, socket.MaxBodyBytes)
	}
	return body, nil
}
