package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/git"
)

// pull fast-forwards the own checkout of every registry repo of the workspace, never a run worktree, and prints one
// line per repo. It fails when a repo cannot be read or fetched.
func pull(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: autopilot pull")
		return exitUsage
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "autopilot pull: cannot read the working folder: %v\n", err)
		return exitError
	}
	if slices.Contains(strings.Split(filepath.ToSlash(cwd), "/"), domain.RunsFolder) {
		fmt.Fprintf(stderr, "autopilot pull: refused in a run worktree (%s): run it from the control room\n", domain.RunsFolder)
		return exitError
	}
	settingsDir, err := findSettings(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "autopilot pull: %v\n", err)
		return exitError
	}
	settings, registry, err := loadConfig(settingsDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	g := git.New()
	code := exitOK
	var seen []string
	for _, p := range registry.Projects {
		for _, r := range p.Repos {
			if slices.Contains(seen, r.Name) {
				continue
			}
			seen = append(seen, r.Name)
			pulled, err := g.Pull(context.Background(), settings.RepoPath(r.Name))
			if err != nil {
				fmt.Fprintf(stdout, "%s: error: %v\n", r.Name, err)
				code = exitError
				continue
			}
			fmt.Fprintf(stdout, "%s: %s\n", r.Name, pulled.Result)
		}
	}
	return code
}

// findSettings returns the nearest .workspace/autopilot folder above dir.
func findSettings(dir string) (string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		candidate := filepath.Join(d, ".workspace", "autopilot")
		info, err := os.Stat(candidate)
		if err == nil && info.IsDir() {
			return candidate, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
			return "", fmt.Errorf("cannot check %s: %w", d, err)
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no folder with .workspace/autopilot/ above %s: run inside the workspace folder", dir)
		}
	}
}
