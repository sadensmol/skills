package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/sadensmol/autopilot/internal/controller/socket"
)

// exit codes of the verbs.
const (
	ExitOK          = 0
	ExitError       = 1
	ExitUsage       = 2
	ExitServiceDown = 3
	ExitPending     = 75
	ExitPaused      = 76
)

type Env struct {
	Getenv func(string) string
	Getwd  func() (string, error)
	// AgtermBin is the agtermctl program of the item commands; empty means agtermctl from PATH.
	AgtermBin string
}

// IsVerb reports whether name is a verb this CLI sends to the service.
func IsVerb(name string) bool {
	_, ok := specs[name]
	return ok
}

// Run sends one verb to the service and returns the exit code.
func Run(args []string, env Env, stdout, stderr io.Writer) int {
	if len(args) == 0 || !IsVerb(args[0]) {
		fmt.Fprintln(stderr, "usage: autopilot ping | post | status | ask | red | gate | comment | subtask | pr | cards-reconcile | rework | pr-test | test-stop | pr-review | pr-review-status | post-deploy | post-deploy-done | manual | runs | cancel | resume | finish | merge-fix | test-answer | test-bug | request-answer | request-test | request-issue | request-issues | request-reopen | channel-history | issue | start | priority | restart | inbox | fault | tell | host-wait")
		return ExitUsage
	}
	spec := specs[args[0]]
	req, err := buildRequest(spec, args[1:])
	if err != nil {
		fmt.Fprintf(stderr, "autopilot %s: %v\nusage: %s\n", args[0], err, spec.usage)
		return ExitUsage
	}
	// the control room's inbox is the owner's: a run takes only its own lines
	if IsOwnerVerb(args[0]) || (req.Verb == socket.VerbInbox && req.Key == "") {
		if err := refuseInRunWorktree(env, args[0]); err != nil {
			fmt.Fprintf(stderr, "autopilot %s: %v\n", args[0], err)
			return ExitError
		}
	}
	if req.Verb == socket.VerbSwitchHarness {
		if err := refuseOtherRunSwitch(env, req.Key); err != nil {
			fmt.Fprintf(stderr, "autopilot %s: %v\n", args[0], err)
			return ExitError
		}
	}
	path, err := SocketPath(env)
	if err != nil {
		fmt.Fprintf(stderr, "autopilot %s: %v\n", args[0], err)
		return ExitError
	}
	if req.Verb == socket.VerbInbox {
		req.Session = nativeSession(env)
		return waitInbox(path, req, stdout, stderr)
	}
	if req.Verb == socket.VerbProjectPriority && req.Key != "" {
		switch env.Getenv("AUTOPILOT_HARNESS") {
		case "opencode":
			req.Session = env.Getenv("OPENCODE_SESSION_ID")
		case "claude":
			req.Session = claudeSession(env)
		case "antigravity":
			req.Session = nativeSession(env)
		default:
			req.Session = nativeSession(env)
			if env.Getenv("ANTIGRAVITY_CONVERSATION_ID") == "" && env.Getenv("OPENCODE_SESSION_ID") != "" {
				req.Session = env.Getenv("OPENCODE_SESSION_ID")
			}
		}
	}
	resp, err := socket.Call(context.Background(), path, req)
	if errors.Is(err, socket.ErrServiceDown) {
		fmt.Fprintf(stderr, "autopilot %s: %v\n", args[0], err)
		return ExitServiceDown
	}
	if err != nil {
		fmt.Fprintf(stderr, "autopilot %s: %v\n", args[0], err)
		return ExitError
	}
	if resp.Output != "" {
		fmt.Fprintln(stdout, trimNewline(resp.Output))
	}
	if resp.Error != "" {
		fmt.Fprintf(stderr, "autopilot %s: %s\n", args[0], resp.Error)
	}
	switch resp.Code {
	case socket.CodeOK:
		return ExitOK
	case socket.CodePending:
		return ExitPending
	case socket.CodePaused:
		return ExitPaused
	default:
		return ExitError
	}
}

// inboxRetry is the pause before a waiter asks again: the service restarts, or the wait ended with no line.
const inboxRetry = 2 * time.Second

// waitInbox waits until the service answers with lines, also across a restart of the service, and prints them. Only
// an error of the request itself ends it without lines.
func waitInbox(path string, req socket.Request, stdout, stderr io.Writer) int {
	for {
		resp, err := socket.Call(context.Background(), path, req)
		switch {
		case err != nil, resp.Code == socket.CodePending:
			time.Sleep(inboxRetry)
		case resp.Code != socket.CodeOK:
			fmt.Fprintf(stderr, "autopilot inbox: %s\n", resp.Error)
			return ExitError
		default:
			fmt.Fprintln(stdout, trimNewline(resp.Output))
			return ExitOK
		}
	}
}

func buildRequest(spec verbSpec, args []string) (socket.Request, error) {
	pos, flags, err := parse(spec, args)
	if err != nil {
		return socket.Request{}, err
	}
	return spec.build(pos, flags)
}

func trimNewline(s string) string {
	for len(s) > 0 && s[len(s)-1] == '\n' {
		s = s[:len(s)-1]
	}
	return s
}
