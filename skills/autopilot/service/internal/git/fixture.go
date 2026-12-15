package git

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

type FixtureTree struct { Head string; Branch string; Default string }

func (g *Git) FixtureTree(ctx context.Context, dir, defaultBranch string) (FixtureTree, error) {
	status, err := g.run(ctx, dir, "status", "--porcelain", "--untracked-files=all")
	if err != nil { return FixtureTree{}, fmt.Errorf("cannot inspect fixture checkout: %w", err) }
	if status != "" { return FixtureTree{}, errors.New("fixture checkout must be clean") }
	branch, err := g.run(ctx, dir, "symbolic-ref", "--short", "HEAD")
	if err != nil { return FixtureTree{}, fmt.Errorf("fixture checkout requires a named branch: %w", err) }
	head, err := g.run(ctx, dir, "rev-parse", "HEAD^{commit}")
	if err != nil { return FixtureTree{}, fmt.Errorf("cannot read fixture head: %w", err) }
	refs, err := g.run(ctx, dir, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil { return FixtureTree{}, fmt.Errorf("cannot identify actual default branch: %w", err) }
	if !strings.Contains(refs, fmt.Sprintf("ref: refs/heads/%s\tHEAD", defaultBranch)) { return FixtureTree{}, errors.New("configured fixture baseline is not the remote's actual default branch") }
	if _, err := g.run(ctx, dir, "fetch", "--quiet", "origin", fmt.Sprintf("refs/heads/%s:refs/remotes/origin/%s", defaultBranch, defaultBranch)); err != nil { return FixtureTree{}, fmt.Errorf("cannot fetch fixture default branch: %w", err) }
	baseline, err := g.run(ctx, dir, "rev-parse", "--verify", fmt.Sprintf("refs/remotes/origin/%s^{commit}", defaultBranch))
	if err != nil { return FixtureTree{}, fmt.Errorf("cannot pin fixture baseline: %w", err) }
	return FixtureTree{Head:head, Branch:branch, Default:baseline}, nil
}

type PrepareFixtureData struct {
	Dir string
	DefaultBranch string
	Before string
	Branch string
	RejectedBranch string
	RejectedSHA string
}

func (g *Git) FixtureRef(ctx context.Context, dir, branch, sha string) error {
	actual, err := g.run(ctx, dir, "rev-parse", "--verify", fmt.Sprintf("refs/heads/%s^{commit}", branch))
	if err != nil { return fmt.Errorf("cannot verify rejected fixture branch: %w", err) }
	if actual != sha { return errors.New("rejected fixture branch changed") }
	return nil
}

func (g *Git) PrepareFixture(ctx context.Context, d PrepareFixtureData) error {
	tree, err := g.FixtureTree(ctx, d.Dir, d.DefaultBranch)
	if err != nil { return err }
	if tree.Default != d.Before { return errors.New("fixture default branch moved after reservation") }
	rejected, err := g.run(ctx, d.Dir, "rev-parse", "--verify", fmt.Sprintf("refs/heads/%s^{commit}", d.RejectedBranch))
	if err != nil { return fmt.Errorf("cannot preserve rejected fixture branch: %w", err) }
	if rejected != d.RejectedSHA { return errors.New("rejected fixture branch no longer identifies its immutable commit") }
	if tree.Branch == d.Branch && tree.Head == d.Before { return nil }
	if tree.Branch != d.RejectedBranch || tree.Head != d.RejectedSHA { return errors.New("fixture replacement refuses an unexpected branch or head") }
	if _, err := g.run(ctx, d.Dir, "switch", "--no-track", "-c", d.Branch, d.Before); err != nil { return fmt.Errorf("cannot create fresh fixture generation branch: %w", err) }
	return nil
}
