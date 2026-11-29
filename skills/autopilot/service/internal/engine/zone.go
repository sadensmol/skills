package engine

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

// dirGlobPattern splits a trailing "/*", "/**", "*" or "**" off a zone pattern.
var dirGlobPattern = regexp.MustCompile(`^(.*?)/?\*{1,2}$`)

func normalize(p string) string {
	return strings.TrimPrefix(strings.ReplaceAll(p, `\`, "/"), "./")
}

// changedSince lists the files of the git folder cwd that differ from commit base or are untracked. Renames are not
// detected: both the old and the new path are listed.
func changedSince(ctx context.Context, cwd, base string) ([]string, error) {
	changed, err := gitNames(ctx, cwd, "diff", "--name-only", "--no-renames", "-z", base)
	if err != nil {
		return nil, fmt.Errorf("cannot list changed files in %s: %w", cwd, err)
	}
	untracked, err := gitNames(ctx, cwd, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("cannot list untracked files in %s: %w", cwd, err)
	}
	files := append(changed, untracked...)
	slices.Sort(files)
	return files, nil
}

func headSHA(ctx context.Context, cwd string) (string, error) {
	out, err := gitOutput(ctx, cwd, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", fmt.Errorf("cannot read HEAD of %s: %w", cwd, err)
	}
	return strings.TrimSpace(out), nil
}

func gitNames(ctx context.Context, cwd string, args ...string) ([]string, error) {
	out, err := gitOutput(ctx, cwd, args...)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Split(out, "\x00") {
		if n != "" {
			names = append(names, n)
		}
	}
	return names, nil
}

func gitOutput(ctx context.Context, cwd string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = cwd
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %s: %w", args[0], strings.TrimSpace(stderr.String()), err)
	}
	return stdout.String(), nil
}

func zoneAllows(file, zone string) bool {
	z := normalize(zone)
	if z == "*" || z == "**" {
		return true
	}
	if m := dirGlobPattern.FindStringSubmatch(z); m != nil {
		return file == m[1] || strings.HasPrefix(file, m[1]+"/")
	}
	return file == z
}

// OutsideZones returns the changed files that no zone allows, in the order given.
func OutsideZones(changed, zones []string) []string {
	var outside []string
	for _, f := range changed {
		f = normalize(f)
		allowed := false
		for _, z := range zones {
			if zoneAllows(f, z) {
				allowed = true
				break
			}
		}
		if !allowed {
			outside = append(outside, f)
		}
	}
	return outside
}
