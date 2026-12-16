package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sadensmol/autopilot/internal/opencode"
)

const (
	openCodeRequestTimeout = 30 * time.Second
	openCodeLoadPoll       = 200 * time.Millisecond
	openCodeLoadWait       = 2 * time.Minute
)

// openCodeLauncher is the launcher of `autopilot opencode`; tests replace its server and its terminal.
var openCodeLauncher = func(dir string) opencode.Launcher {
	return opencode.Launcher{
		Dir:         dir,
		Env:         os.Environ(),
		StartServer: opencode.StartServer,
		Exec:        opencode.Exec,
		Client:      &http.Client{Timeout: openCodeRequestTimeout},
		Poll:        openCodeLoadPoll,
		LoadWait:    openCodeLoadWait,
	}
}

// openCode runs an unattended OpenCode pane in the current folder: a private server with the environment of the
// pane, a new session that gets --prompt (or the existing --session), then the terminal of that session.
func openCode(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("opencode", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var d opencode.LaunchData
	fs.StringVar(&d.Agent, "agent", "", "agent of a new session (default: the default agent of the OpenCode config)")
	fs.StringVar(&d.Model, "model", "", "model of a new session, provider/model#variant (default: the model of the agent)")
	fs.StringVar(&d.Prompt, "prompt", "", "first prompt of a new session")
	fs.StringVar(&d.Session, "session", "", "existing session to open")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 || (d.Prompt == "") == (d.Session == "") {
		fmt.Fprintln(stderr, "usage: autopilot opencode [--agent A] [--model provider/model#variant] --prompt TEXT | --session ID")
		return exitUsage
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "autopilot opencode: cannot read the current folder: %v\n", err)
		return exitError
	}
	// OpenCode keys a location by its physical path: a symlinked one opens cold and loses the agents
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "autopilot opencode: cannot resolve %s: %v\n", cwd, err)
		return exitError
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := openCodeLauncher(dir).Launch(ctx, d); err != nil {
		fmt.Fprintf(stderr, "autopilot opencode: %v\n", err)
		return exitError
	}
	return exitOK
}
