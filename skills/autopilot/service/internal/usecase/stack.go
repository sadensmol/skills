package usecase

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

// IStackRuns is the part of the run store that the stack base reads.
type IStackRuns interface {
	IOpenPRRuns
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
}

type StackData struct {
	Registry config.Registry
	Runs     IStackRuns
	GH       IPROpenGit
}

// Stack names the base branch of a new PR: PRs of one GitHub repo stack on the newest open autopilot PR, so they
// merge from the lower number to the higher one.
type Stack struct {
	d StackData
}

func NewStack(d StackData) *Stack {
	return &Stack{d: d}
}

// Base is the line that names the base branch of the new PR of repo in run key: the head branch of the open
// registered PR of another active run in the same GitHub repo with the highest number, or the default branch.
func (s *Stack) Base(ctx context.Context, key domain.IssueKey, repo string) (string, error) {
	run, err := s.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return "", fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return "", fmt.Errorf("run %s has ended", key)
	}
	project, err := runProject(s.d.Registry, run)
	if err != nil {
		return "", err
	}
	configured, ok := project.Repo(repo)
	if !ok {
		return "", fmt.Errorf("repo %s is not a repo of product %s", repo, run.Product)
	}
	prs, err := openPRs(ctx, s.d.Runs, key, "", repo)
	if err != nil {
		return "", err
	}
	if len(prs) == 0 {
		return fmt.Sprintf("base: %s", configured.DefaultBranch), nil
	}
	top := prs[len(prs)-1]
	pr, err := s.d.GH.View(ctx, top.ref.URL())
	if err != nil {
		return "", fmt.Errorf("cannot read the PR %s: %w", top.ref.URL(), err)
	}
	if pr.HeadRefName == "" {
		return "", fmt.Errorf("the PR %s reports no head branch", top.ref.URL())
	}
	return fmt.Sprintf("base: %s (%s %s)", pr.HeadRefName, top.run.IssueKey, top.ref.URL()), nil
}
