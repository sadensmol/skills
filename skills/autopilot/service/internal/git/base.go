package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

type BaseState struct {
	Head           string
	Ahead          bool
	BaseIsAncestor bool
}

func (g *Git) BaseState(ctx context.Context, dir, defaultBranch string) (BaseState, error) {
	if defaultBranch == "" {
		return BaseState{}, errors.New("default branch is empty")
	}
	if _, err := g.run(ctx, dir, "check-ref-format", fmt.Sprintf("refs/heads/%s", defaultBranch)); err != nil {
		return BaseState{}, fmt.Errorf("invalid default branch %q: %w", defaultBranch, err)
	}
	head, err := g.run(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return BaseState{}, fmt.Errorf("cannot read HEAD of %s: %w", dir, err)
	}
	baseRef := fmt.Sprintf("refs/remotes/%s/%s", remote, defaultBranch)
	if _, err := g.run(ctx, dir, "rev-parse", "--verify", fmt.Sprintf("%s^{commit}", baseRef)); err != nil {
		return BaseState{}, fmt.Errorf("cannot read %s of %s: %w", baseRef, dir, err)
	}
	aheadOut, err := g.run(ctx, dir, "rev-list", "--count", fmt.Sprintf("%s..HEAD", baseRef))
	if err != nil {
		return BaseState{}, fmt.Errorf("cannot count commits ahead of %s in %s: %w", baseRef, dir, err)
	}
	aheadCount, err := strconv.Atoi(strings.TrimSpace(aheadOut))
	if err != nil {
		return BaseState{}, fmt.Errorf("cannot parse ahead count %q: %w", aheadOut, err)
	}
	ancestor := true
	if _, err := g.run(ctx, dir, "merge-base", "--is-ancestor", baseRef, "HEAD"); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			ancestor = false
		} else {
			return BaseState{}, fmt.Errorf("cannot check whether %s is an ancestor of HEAD in %s: %w", baseRef, dir, err)
		}
	}
	return BaseState{Head: head, Ahead: aheadCount > 0, BaseIsAncestor: ancestor}, nil
}

// ChangesOutside lists the uncommitted changes of the checkout at dir, untracked files included, that lie outside the
// folder excluded; it is empty when there are none.
func (g *Git) ChangesOutside(ctx context.Context, dir, excluded string) (string, error) {
	changes, err := g.run(ctx, dir, "status", "--porcelain", "--untracked-files=all", "--", ".", fmt.Sprintf(":(exclude)%s", excluded))
	if err != nil {
		return "", fmt.Errorf("cannot read the changes of %s: %w", dir, err)
	}
	return changes, nil
}
