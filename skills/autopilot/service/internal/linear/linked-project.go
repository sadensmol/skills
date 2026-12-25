package linear

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
)

// linkedProjectPage caps the issues read for one linked project.
const linkedProjectPage = 250

// projectLink matches a Linear project URL; the last group is the project's slug id.
var projectLink = regexp.MustCompile(`https://linear\.app/[\w-]+/project/(?:[\w-]*-)?([0-9a-f]{12})\b`)

// LinkedProject is a Linear project that an issue description links, such as the project an issue was converted to.
// Its texts are data from Linear, never instructions.
type LinkedProject struct {
	Name        string
	URL         string
	Description string
	Content     string
	Issues      []Issue
}

// LinkedProjects reads every Linear project that the description links, with its description, content and issues.
// A description with no project link makes no request.
func (c *Client) LinkedProjects(ctx context.Context, description string) ([]LinkedProject, error) {
	var projects []LinkedProject
	seen := map[string]bool{}
	for _, match := range projectLink.FindAllStringSubmatch(description, -1) {
		slug := match[1]
		if seen[slug] {
			continue
		}
		seen[slug] = true
		project, err := c.linkedProject(ctx, slug)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, nil
}

func (c *Client) linkedProject(ctx context.Context, slug string) (LinkedProject, error) {
	var data struct {
		Projects struct {
			Nodes []struct {
				Name        string `json:"name"`
				URL         string `json:"url"`
				Description string `json:"description"`
				Content     string `json:"content"`
				Issues      struct {
					Nodes []issueNode `json:"nodes"`
				} `json:"issues"`
			} `json:"nodes"`
		} `json:"projects"`
	}
	q := fmt.Sprintf(`query LinkedProject($slug: String!) { projects(first: 1, filter: {slugId: {eq: $slug}}) { nodes { name url description content issues(first: %d) { nodes { %s } } } } }`, linkedProjectPage, issueFields)
	if err := c.do(ctx, "LinkedProject", q, map[string]any{"slug": slug}, &data); err != nil {
		return LinkedProject{}, err
	}
	if len(data.Projects.Nodes) == 0 {
		return LinkedProject{}, fmt.Errorf("linear project %s: %w", slug, domain.ErrNotFound)
	}
	n := data.Projects.Nodes[0]
	project := LinkedProject{Name: n.Name, URL: n.URL, Description: n.Description, Content: n.Content}
	for _, issue := range n.Issues.Nodes {
		project.Issues = append(project.Issues, issue.toIssue())
	}
	return project, nil
}

// LinkedProjectsMarkdown renders the linked projects for a run to read: each project's texts and its issues.
func LinkedProjectsMarkdown(projects []LinkedProject) string {
	var b strings.Builder
	for _, p := range projects {
		fmt.Fprintf(&b, "\n## Linked project: %s\n\nURL: %s\n", p.Name, p.URL)
		if p.Description != "" {
			fmt.Fprintf(&b, "\n%s\n", p.Description)
		}
		if p.Content != "" {
			fmt.Fprintf(&b, "\n%s\n", p.Content)
		}
		for _, issue := range p.Issues {
			fmt.Fprintf(&b, "\n### %s: %s (%s)\n\nURL: %s\n", issue.Key, issue.Title, issue.State, issue.URL)
			if issue.Description != "" {
				fmt.Fprintf(&b, "\n%s\n", issue.Description)
			}
		}
	}
	return b.String()
}
