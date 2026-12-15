package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

type ReviewDiffData struct {
	Dir           string
	Head          string
	Base          string
	DefaultBranch string
}

type ReviewDiff struct {
	Base  string
	Head  string
	Files []string
}

func (g *Git) ReviewDiff(ctx context.Context, d ReviewDiffData) (ReviewDiff, error) {
	if !fullCommit(d.Head) {
		return ReviewDiff{}, errors.New("review scope requires a full pinned head commit")
	}
	head, err := g.run(ctx, d.Dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return ReviewDiff{}, fmt.Errorf("cannot pin review scope HEAD: %w", err)
	}
	if head != d.Head {
		return ReviewDiff{}, errors.New("review scope head differs from the current checkout")
	}
	base := d.Base
	if base == "" {
		if _, err := g.run(ctx, d.Dir, "check-ref-format", fmt.Sprintf("refs/heads/%s", d.DefaultBranch)); err != nil {
			return ReviewDiff{}, fmt.Errorf("cannot validate the review default branch: %w", err)
		}
		base, err = g.run(ctx, d.Dir, "rev-parse", "--verify", fmt.Sprintf("refs/remotes/origin/%s^{commit}", d.DefaultBranch))
		if err != nil {
			base, err = g.run(ctx, d.Dir, "rev-parse", "--verify", fmt.Sprintf("refs/heads/%s^{commit}", d.DefaultBranch))
			if err != nil {
				return ReviewDiff{}, fmt.Errorf("cannot pin the review default branch: %w", err)
			}
		}
	}
	if !fullCommit(base) {
		return ReviewDiff{}, errors.New("review scope requires a full pinned base commit")
	}
	resolved, err := g.run(ctx, d.Dir, "rev-parse", "--verify", fmt.Sprintf("%s^{commit}", base))
	if err != nil {
		return ReviewDiff{}, fmt.Errorf("cannot verify the pinned review base: %w", err)
	}
	if resolved != base {
		return ReviewDiff{}, errors.New("review scope base is not a commit")
	}
	ancestor, err := g.run(ctx, d.Dir, "merge-base", "--all", base, head)
	if err != nil {
		return ReviewDiff{}, fmt.Errorf("cannot establish review base/head ancestry: %w", err)
	}
	if !fullCommit(ancestor) {
		return ReviewDiff{}, errors.New("review scope requires one unambiguous common ancestor")
	}
	if _, err := g.run(ctx, d.Dir, "merge-base", "--is-ancestor", ancestor, head); err != nil {
		return ReviewDiff{}, fmt.Errorf("cannot verify review diff ancestry: %w", err)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", d.Dir, "diff", "--name-only", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", ancestor, head, "--").Output()
	if err != nil {
		return ReviewDiff{}, fmt.Errorf("cannot read the pinned review diff: %w", err)
	}
	diff := ReviewDiff{Base: ancestor, Head: head}
	if len(out) != 0 {
		diff.Files = strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	}
	return diff, nil
}

func fullCommit(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	return strings.IndexFunc(sha, func(c rune) bool { return !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') }) < 0
}

func (g *Git) ReviewFiles(ctx context.Context, dir, sha string) ([]string, error) {
	if !fullCommit(sha) {
		return nil, errors.New("review tree requires a full pinned commit")
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "ls-tree", "-r", "--name-only", "-z", sha, "--").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot list the pinned review tree: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}
