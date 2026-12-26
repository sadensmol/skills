package usecase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

var errNoReviewEvents = errors.New("the service has no record of document review approvals")

// recorded checks that the service recorded this event for the review at its current commit and content.
func (r *DocumentReviews) recorded(ctx context.Context, record domain.DocumentReview, kind domain.ReviewEventKind) error {
	if r.d.Events == nil {
		return errNoReviewEvents
	}
	event, err := r.d.Events.Find(ctx, record.ID, kind)
	if errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("the service has no %s record of review %s", kind, record.ID)
	}
	if err != nil {
		return err
	}
	if !event.Matches(record) {
		return fmt.Errorf("review %s differs from the commit and content the service recorded as %s", record.ID, kind)
	}
	return nil
}

// known reports whether the service opened or approved this review as it is stored; any other stored review is
// never reused or reopened.
func (r *DocumentReviews) known(ctx context.Context, record domain.DocumentReview) bool {
	if r.recorded(ctx, record, domain.ReviewOpened) == nil {
		return true
	}
	if err := r.recorded(ctx, record, domain.ReviewApproved); err != nil {
		log.Info().Ctx(ctx).Err(err).Msgf("stored review %s of %s has no matching service record; it is not reused", record.ID, record.IssueKey)
		return false
	}
	return true
}

func (r *DocumentReviews) recordOpened(ctx context.Context, record domain.DocumentReview) error {
	if r.d.Events == nil {
		return errNoReviewEvents
	}
	return r.d.Events.Add(ctx, domain.DocumentReviewEvent{
		ReviewID: record.ID, Kind: domain.ReviewOpened, IssueKey: record.IssueKey, Repo: record.Repo, SHA: record.SHA,
		ContentSHA256: record.ContentSHA256(), CreatedAt: time.Now().UTC(),
	})
}

// recordApproval records the owner action that the service verified. A page, button or thread approval counts only
// for a review the service opened with the same commit and content.
func (r *DocumentReviews) recordApproval(ctx context.Context, record domain.DocumentReview, source domain.ReviewApprovalSource, evidence string) error {
	if r.d.Events == nil {
		return errNoReviewEvents
	}
	if source != domain.ApprovedByAdoption {
		if err := r.recorded(ctx, record, domain.ReviewOpened); err != nil {
			return err
		}
	}
	if err := r.d.Events.Add(ctx, domain.DocumentReviewEvent{
		ReviewID: record.ID, Kind: domain.ReviewApproved, IssueKey: record.IssueKey, Repo: record.Repo, SHA: record.SHA,
		ContentSHA256: record.ContentSHA256(), Source: source, Evidence: evidence, CreatedAt: time.Now().UTC(),
	}); err != nil {
		return err
	}
	log.Info().Ctx(ctx).Msgf("recorded the %s approval of review %s for %s/%s at %s", source, record.ID, record.IssueKey, record.Repo, record.SHA)
	return nil
}
