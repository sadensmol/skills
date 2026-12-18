package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/gate/profile"
)

const engineUsage = "usage: autopilot item open <base> <id>=<label> ... | item start|done|blocked <base> <id> | item close <base> | item view <base> <id> | work check --repo <dir> --base <dir> --sha <commit> --role builder|qa|reader [--zone <pattern> ...] [--baseline <token>] | work merge --repo <dir> --base <dir> --sha <commit> --incoming <remote-ref> --incoming-sha <commit> --incoming-qa-tests <manifest> | criteria check <criteria.json> --repo <dir> --base <dir>"

// IsEngineCommand reports whether name is a command that runs in this process, not through the service.
func IsEngineCommand(name string) bool {
	return name == "work" || name == "criteria" || name == "item"
}

// engineRun is what a command gets: its positionals and flags. A command returns the problems it found.
type engineRun struct {
	pos   []string
	flags map[string][]string
}

func (e engineRun) flag(name string) string {
	if v := e.flags[name]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

type engineCommand struct {
	valueFlags []string
	// ok and failed are the lines for no problem and for some.
	ok     string
	failed string
	run    func(ctx context.Context, e engineRun) ([]string, error)
}

var errEngineUsage = errors.New("wrong arguments")

var engineCommands = map[string]engineCommand{
	"work check":     {valueFlags: []string{"repo", "base", "sha", "role", "zone", "baseline"}, ok: "work ok", failed: "WORK PROBLEMS", run: workCheck},
	"work merge":     {valueFlags: []string{"repo", "base", "sha", "incoming", "incoming-sha", "incoming-qa-tests"}},
	"criteria check": {valueFlags: []string{"repo", "base"}, ok: "criteria ok", failed: "CRITERIA PROBLEMS", run: criteriaCheck},
}

// RunEngine runs the work, criteria and item commands and returns the exit code.
func RunEngine(args []string, env Env, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		fmt.Fprintln(stderr, engineUsage)
		return ExitUsage
	}
	if args[0] == "item" {
		return runItem(args[1:], env, stdout, stderr)
	}
	name := fmt.Sprintf("%s %s", args[0], args[1])
	cmd, ok := engineCommands[name]
	if !ok {
		fmt.Fprintf(stderr, "autopilot: unknown command %q\n%s\n", name, engineUsage)
		return ExitUsage
	}
	pos, flags, err := parse(verbSpec{valueFlags: cmd.valueFlags}, args[2:])
	if err != nil {
		fmt.Fprintf(stderr, "autopilot %s: %v\n%s\n", name, err, engineUsage)
		return ExitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if name == "work merge" {
		e := engineRun{pos: pos, flags: flags}
		d := engine.MergeWorkData{Repo: e.flag("repo"), Base: e.flag("base"), SHA: e.flag("sha"), Incoming: e.flag("incoming"), IncomingSHA: e.flag("incoming-sha"), IncomingQATests: e.flag("incoming-qa-tests")}
		if len(pos) != 0 || d.Repo == "" || d.Base == "" || d.SHA == "" || d.Incoming == "" || d.IncomingSHA == "" || d.IncomingQATests == "" {
			fmt.Fprintln(stderr, engineUsage)
			return ExitUsage
		}
		token, err := engine.MergeWork(ctx, d)
		if err != nil {
			fmt.Fprintf(stderr, "autopilot work merge: %v\n", err)
			return ExitError
		}
		fmt.Fprintf(stdout, "work baseline %s\n", token)
		return ExitOK
	}
	problems, err := cmd.run(ctx, engineRun{pos: pos, flags: flags})
	switch {
	case errors.Is(err, errEngineUsage):
		fmt.Fprintf(stderr, "autopilot %s: %v\n%s\n", name, err, engineUsage)
		return ExitUsage
	case err != nil:
		fmt.Fprintf(stderr, "autopilot %s: %v\n", name, err)
		return ExitError
	case len(problems) > 0:
		fmt.Fprintf(stderr, "%s:\n  - %s\n", cmd.failed, strings.Join(problems, "\n  - "))
		return ExitError
	}
	fmt.Fprintln(stdout, cmd.ok)
	return ExitOK
}

func workCheck(ctx context.Context, e engineRun) ([]string, error) {
	d := engine.WorkData{
		Repo: e.flag("repo"), Base: e.flag("base"), SHA: e.flag("sha"),
		Role: engine.WorkRole(e.flag("role")), Zones: e.flags["zone"], Baseline: e.flag("baseline"),
	}
	if len(e.pos) != 0 || d.Repo == "" || d.Base == "" || d.SHA == "" || d.Role == "" {
		return nil, errEngineUsage
	}
	return engine.CheckWork(ctx, d)
}

func criteriaCheck(_ context.Context, e engineRun) ([]string, error) {
	repo, base := e.flag("repo"), e.flag("base")
	if len(e.pos) != 1 || repo == "" || base == "" {
		return nil, errEngineUsage
	}
	c, err := engine.LoadCriteria(e.pos[0])
	if err != nil {
		return nil, err
	}
	var files []string
	for _, cr := range c.Criteria {
		for _, t := range cr.Tests {
			// a criterion test can live in another repo of the product
			if _, err := os.Stat(filepath.Join(repo, t.File)); err == nil {
				files = append(files, t.File)
			}
		}
	}
	// the test files pick the folder, so a web app's tests in a subfolder are checked by its own profile
	dir, err := profile.TestDirFor(repo, nil, files)
	if err != nil {
		return nil, err
	}
	prof, err := profile.Detect(dir, nil)
	if err != nil {
		return nil, err
	}
	qaFiles, err := engine.LoadQATestManifest(base)
	if err != nil {
		return nil, err
	}
	problems := append(engine.ValidateCriteria(c, prof.Language), engine.QAOwnershipProblems(c, qaFiles)...)
	return append(problems, engine.ValidateQATestsExist(repo, qaFiles)...), nil
}
