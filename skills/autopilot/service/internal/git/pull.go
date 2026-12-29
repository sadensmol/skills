package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// Pulled says what Pull did to one checkout.
type Pulled struct {
	// Result is a short line for the owner: up to date, pulled N commits, or why the checkout was left alone.
	Result string
	// Changed is set when the checkout moved to a new commit.
	Changed bool
}

// Pull fast-forwards a repo's own checkout to its upstream branch. It never touches a worktree, a detached HEAD or a
// branch without an upstream, and it never discards a local change: git refuses the fast-forward then, and the
// checkout stays as it was.
func (g *Git) Pull(ctx context.Context, repo string) (Pulled, error) {
	info, err := os.Stat(filepath.Join(repo, ".git"))
	if err != nil {
		return Pulled{}, fmt.Errorf("cannot read the checkout %s: %w", repo, err)
	}
	if !info.IsDir() {
		return Pulled{Result: "skipped: a worktree, not the repo's own checkout"}, nil
	}
	if _, err := g.run(ctx, repo, "fetch", "--quiet", "--prune", remote); err != nil {
		return Pulled{}, fmt.Errorf("cannot fetch %s: %w", repo, err)
	}
	branch, err := g.run(ctx, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return Pulled{Result: "skipped: HEAD is detached"}, nil
	}
	upstream, err := g.run(ctx, repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	if err != nil {
		return Pulled{Result: fmt.Sprintf("skipped: branch %s has no upstream", branch)}, nil
	}
	behind, err := g.run(ctx, repo, "rev-list", "--count", "HEAD..@{u}")
	if err != nil {
		return Pulled{}, fmt.Errorf("cannot count the commits of %s behind %s: %w", branch, upstream, err)
	}
	if behind == "0" {
		return Pulled{Result: fmt.Sprintf("up to date on %s", branch)}, nil
	}
	if _, err := g.run(ctx, repo, "merge", "--ff-only", "--quiet", "@{u}"); err != nil {
		return Pulled{Result: fmt.Sprintf("not pulled: %s is %s commits behind %s and git refused the fast-forward (%v)", branch, behind, upstream, err)}, nil
	}
	return Pulled{Result: fmt.Sprintf("pulled %s commits on %s", behind, branch), Changed: true}, nil
}
