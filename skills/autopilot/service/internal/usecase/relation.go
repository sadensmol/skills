package usecase

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
)

// The kinds of relation that the control room sets between two issues.
const (
	RelationBlockedBy = "blocked-by"
	RelationRelated   = "related"
)

type IRelationLinear interface {
	IssueByKey(ctx context.Context, key string) (linear.Issue, error)
	Blockers(ctx context.Context, key string) ([]linear.IssueRef, error)
	Block(ctx context.Context, blockerID, blockedID string) error
	Relate(ctx context.Context, issueID, otherID string) error
}

// Relation marks in Linear how two issues belong together.
type Relation struct {
	linear  IRelationLinear
	mu      sync.Mutex
	onBlock func(domain.IssueKey)
}

func NewRelation(linear IRelationLinear) *Relation {
	return &Relation{linear: linear}
}

func (r *Relation) OnBlock(fn func(domain.IssueKey)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onBlock = fn
}

// RelationData says that issue Key is Kind (blocked-by or related) issue Other.
type RelationData struct {
	Key   domain.IssueKey
	Kind  string
	Other domain.IssueKey
}

func (r *Relation) Set(ctx context.Context, d RelationData) error {
	if d.Kind != RelationBlockedBy && d.Kind != RelationRelated {
		return fmt.Errorf("%q is not a relation: use %s or %s", d.Kind, RelationBlockedBy, RelationRelated)
	}
	issue, err := r.issue(ctx, d.Key)
	if err != nil {
		return err
	}
	other, err := r.issue(ctx, d.Other)
	if err != nil {
		return err
	}
	if issue.Key == other.Key {
		return fmt.Errorf("%s cannot relate to itself", issue.Key)
	}
	if d.Kind == RelationRelated {
		if err := r.linear.Relate(ctx, issue.ID, other.ID); err != nil {
			return fmt.Errorf("cannot relate %s to %s: %w", issue.Key, other.Key, err)
		}
		log.Info().Ctx(ctx).Msgf("%s is related to %s", issue.Key, other.Key)
		return nil
	}
	blockers, err := r.linear.Blockers(ctx, other.Key)
	if err != nil {
		return fmt.Errorf("cannot read the blockers of %s: %w", other.Key, err)
	}
	if slices.ContainsFunc(blockers, func(b linear.IssueRef) bool { return b.Key == issue.Key }) {
		return fmt.Errorf("%s already blocks %s: they cannot wait for each other", issue.Key, other.Key)
	}
	if err := r.linear.Block(ctx, other.ID, issue.ID); err != nil {
		return fmt.Errorf("cannot mark %s as blocked by %s: %w", issue.Key, other.Key, err)
	}
	r.mu.Lock()
	onBlock := r.onBlock
	r.mu.Unlock()
	if onBlock != nil {
		onBlock(domain.IssueKey(issue.Key))
	}
	log.Info().Ctx(ctx).Msgf("%s is blocked by %s", issue.Key, other.Key)
	return nil
}

func (r *Relation) issue(ctx context.Context, key domain.IssueKey) (linear.Issue, error) {
	if !issueKeyPattern.MatchString(string(key)) {
		return linear.Issue{}, fmt.Errorf("%q is not an issue key", key)
	}
	issue, err := r.linear.IssueByKey(ctx, strings.ToUpper(string(key)))
	if err != nil {
		return linear.Issue{}, fmt.Errorf("cannot read issue %s: %w", key, err)
	}
	return issue, nil
}
