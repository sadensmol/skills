package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/engine"
)

const (
	agtermSocketEnv  = "AGTERM_SOCKET"
	agtermSessionEnv = "AGTERM_SESSION_ID"
	claudeSessionEnv = "CLAUDE_CODE_SESSION_ID"
	// agyConversationEnv is set for every command that agy runs; an agy started from a Claude Code shell also
	// inherits claudeSessionEnv, so it is read first
	agyConversationEnv = "ANTIGRAVITY_CONVERSATION_ID"
	claudeConfigEnv    = "CLAUDE_CONFIG_DIR"
	defaultAgtermBin   = "agtermctl"
	itemViewPoll       = time.Second
)

var itemStates = map[string]engine.ItemState{"start": engine.ItemActive, "done": engine.ItemDone, "blocked": engine.ItemBlocked}

// runItem runs an item command. The rows only show the work, so a problem with agterm is a warning and exit 0.
func runItem(args []string, env Env, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, engineUsage)
		return ExitUsage
	}
	if len(args) < 2 {
		return usage()
	}
	verb, base, rest := args[0], args[1], args[2:]
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if verb == "view" {
		if len(rest) != 1 {
			return usage()
		}
		view := engine.ItemView{Base: base, ID: rest[0], Projects: claudeProjects(env), Out: stdout, Poll: itemViewPoll}
		if err := view.Run(ctx); err != nil {
			fmt.Fprintf(stderr, "autopilot item view: %v\n", err)
			return ExitError
		}
		return ExitOK
	}
	rows, problem := newRows(env)
	var warnings []string
	var err error
	switch state, isState := itemStates[verb]; {
	case verb == "open" && len(rest) > 0:
		open := make([]engine.OpenItem, 0, len(rest))
		for _, arg := range rest {
			id, label, ok := strings.Cut(arg, "=")
			if !ok {
				return usage()
			}
			open = append(open, engine.OpenItem{ID: id, Label: label})
		}
		if problem == "" {
			warnings, err = rows.Open(ctx, base, open)
		}
	case isState && len(rest) == 1:
		if problem == "" {
			warnings, err = rows.Set(ctx, base, rest[0], state)
		}
	case verb == "close" && len(rest) == 0:
		if problem == "" {
			warnings, err = rows.Close(ctx, base)
		}
	default:
		return usage()
	}
	if problem != "" {
		warnings = []string{problem}
	}
	for _, w := range warnings {
		fmt.Fprintf(stderr, "WARN %s\n", w)
	}
	if err != nil {
		fmt.Fprintf(stderr, "autopilot item %s: %v\n", verb, err)
		return ExitError
	}
	return ExitOK
}

// newRows returns what is missing for rows, such as a session outside agterm, as the second value.
func newRows(env Env) (*engine.Rows, string) {
	socket, session := env.Getenv(agtermSocketEnv), env.Getenv(agtermSessionEnv)
	if socket == "" || session == "" {
		return nil, fmt.Sprintf("no rows: %s or %s is not set", agtermSocketEnv, agtermSessionEnv)
	}
	program, err := os.Executable()
	if err != nil {
		return nil, fmt.Sprintf("no rows: cannot find the autopilot binary: %v", err)
	}
	bin := env.AgtermBin
	if bin == "" {
		bin = defaultAgtermBin
	}
	return engine.NewRows(engine.RowsData{
		Rows: agterm.New(bin, socket), RunSession: session, ClaudeSession: claudeSession(env),
		Program: program, Now: time.Now,
	}), ""
}

// claudeSession is the Claude Code session of the caller; empty inside agy, whose subagents the item view cannot read.
func claudeSession(env Env) string {
	if env.Getenv(agyConversationEnv) != "" {
		return ""
	}
	return env.Getenv(claudeSessionEnv)
}

// nativeSession is the caller's agy conversation, else its Claude Code session; empty in OpenCode.
func nativeSession(env Env) string {
	if conversation := env.Getenv(agyConversationEnv); conversation != "" {
		return conversation
	}
	return env.Getenv(claudeSessionEnv)
}

func claudeProjects(env Env) string {
	config := env.Getenv(claudeConfigEnv)
	if config == "" {
		config = filepath.Join(env.Getenv("HOME"), ".claude")
	}
	return filepath.Join(config, "projects")
}
