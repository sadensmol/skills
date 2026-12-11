package linear

import (
	"context"
	"fmt"

	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	// StateCompleted and StateCanceled are the Linear status types that end an issue.
	StateCompleted = "completed"
	StateCanceled  = "canceled"
	relationBlocks = "blocks"
	// relationRelated links two issues with no order between them.
	relationRelated = "related"
	relationsPage   = 50
	searchPage      = 50
)

// IssueRef is a short view of an issue: enough to list it or to decide whether it still blocks another.
type IssueRef struct {
	Key       string
	Title     string
	State     string
	StateType string
}

// Done reports whether the issue's status ends it as finished work.
func (r IssueRef) Done() bool {
	return r.StateType == StateCompleted
}

type refNode struct {
	Identifier string `json:"identifier"`
	Title      string `json:"title"`
	State      *struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"state"`
}

func (n refNode) toRef() IssueRef {
	ref := IssueRef{Key: n.Identifier, Title: n.Title}
	if n.State != nil {
		ref.State = n.State.Name
		ref.StateType = n.State.Type
	}
	return ref
}

// Block makes the issue blockerID block the issue blockedID: Linear shows the second one as blocked by the first.
func (c *Client) Block(ctx context.Context, blockerID, blockedID string) error {
	return c.createRelation(ctx, "Block", map[string]any{"issueId": blockerID, "relatedIssueId": blockedID, "type": relationBlocks})
}

// Relate marks two issues as related, with no order between them.
func (c *Client) Relate(ctx context.Context, issueID, otherID string) error {
	return c.createRelation(ctx, "Relate", map[string]any{"issueId": issueID, "relatedIssueId": otherID, "type": relationRelated})
}

func (c *Client) createRelation(ctx context.Context, operation string, input map[string]any) error {
	var data struct {
		IssueRelationCreate struct {
			Success bool `json:"success"`
		} `json:"issueRelationCreate"`
	}
	q := fmt.Sprintf(`mutation %s($input: IssueRelationCreateInput!) { issueRelationCreate(input: $input) { success } }`, operation)
	if err := c.do(ctx, operation, q, map[string]any{"input": input}, &data); err != nil {
		return err
	}
	if !data.IssueRelationCreate.Success {
		return fmt.Errorf("linear %s: not successful", operation)
	}
	return nil
}

// Blockers lists the issues that block the issue with this key, as its blocked-by relations in Linear say.
func (c *Client) Blockers(ctx context.Context, key string) ([]IssueRef, error) {
	var data struct {
		Issue *struct {
			InverseRelations struct {
				Nodes []struct {
					Type  string   `json:"type"`
					Issue *refNode `json:"issue"`
				} `json:"nodes"`
			} `json:"inverseRelations"`
		} `json:"issue"`
	}
	q := fmt.Sprintf(`query Blockers($id: String!) { issue(id: $id) { inverseRelations(first: %d) { nodes { type issue { identifier title state { name type } } } } } }`, relationsPage)
	if err := c.do(ctx, "Blockers", q, map[string]any{"id": key}, &data); err != nil {
		return nil, err
	}
	if data.Issue == nil {
		return nil, fmt.Errorf("linear issue %s: %w", key, domain.ErrNotFound)
	}
	blockers := []IssueRef{}
	for _, n := range data.Issue.InverseRelations.Nodes {
		if n.Type == relationBlocks && n.Issue != nil {
			blockers = append(blockers, n.Issue.toRef())
		}
	}
	return blockers, nil
}

type SearchIssuesData struct {
	TeamKey string
	// ProjectID limits the search to one Linear project; it is empty for the whole team.
	ProjectID string
	// Word, when set, must be in the title or the description.
	Word string
}

// SearchIssues lists the issues of a team that are not canceled, the most recently updated first.
func (c *Client) SearchIssues(ctx context.Context, d SearchIssuesData) ([]IssueRef, error) {
	filter := map[string]any{
		"team":  map[string]any{"key": map[string]any{"eq": d.TeamKey}},
		"state": map[string]any{"type": map[string]any{"neq": StateCanceled}},
	}
	if d.ProjectID != "" {
		filter["project"] = map[string]any{"id": map[string]any{"eq": d.ProjectID}}
	}
	if d.Word != "" {
		filter["or"] = []any{
			map[string]any{"title": map[string]any{"containsIgnoreCase": d.Word}},
			map[string]any{"description": map[string]any{"containsIgnoreCase": d.Word}},
		}
	}
	var data struct {
		Issues struct {
			Nodes []refNode `json:"nodes"`
		} `json:"issues"`
	}
	q := fmt.Sprintf(`query SearchIssues($filter: IssueFilter) { issues(first: %d, orderBy: updatedAt, filter: $filter) { nodes { identifier title state { name type } } } }`, searchPage)
	if err := c.do(ctx, "SearchIssues", q, map[string]any{"filter": filter}, &data); err != nil {
		return nil, err
	}
	refs := make([]IssueRef, 0, len(data.Issues.Nodes))
	for _, n := range data.Issues.Nodes {
		refs = append(refs, n.toRef())
	}
	return refs, nil
}
