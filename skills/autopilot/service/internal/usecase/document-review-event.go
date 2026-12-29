package usecase

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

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
	if !event.Matches(record, record.SHA) {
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
	snapshots, err := r.snapshotDigest(record, false)
	if err != nil {
		return err
	}
	if err := r.d.Events.Add(ctx, domain.DocumentReviewEvent{
		ReviewID: record.ID, Kind: domain.ReviewOpened, IssueKey: record.IssueKey, Repo: record.Repo, SHA: record.SHA,
		ContentSHA256: record.ContentSHA256(), SnapshotSHA256: snapshots, CreatedAt: time.Now().UTC(),
	}); err != nil {
		return err
	}
	return r.snapshotsIntact(ctx, record)
}

// snapshotPath is where the service keeps the page copy of a reviewed file, in its own review folder.
func (r *DocumentReviews) snapshotPath(record domain.DocumentReview, file string) (string, error) {
	if uuid.Validate(record.ID) != nil {
		return "", fmt.Errorf("review id %q is not one the service issues", record.ID)
	}
	if file == "" || path.IsAbs(file) || path.Clean(file) != file || file == ".." || strings.HasPrefix(file, "../") || strings.ContainsAny(file, "\\\r\n") {
		return "", fmt.Errorf("reviewed file %q is not a clean repo-relative path", file)
	}
	return filepath.Join(r.d.Dir, record.ID, "documents", filepath.FromSlash(file)), nil
}

// snapshotDigest digests the page copies of a review: as they are in the service's own review folder when onDisk,
// else as the service wrote them, which only a review it just created in memory knows.
func (r *DocumentReviews) snapshotDigest(record domain.DocumentReview, onDisk bool) (string, error) {
	var lines []string
	for _, doc := range append(append([]domain.ReviewedDocument{}, record.Documents...), record.Assets...) {
		digest := doc.SHA256
		if doc.SnapshotSHA256 != "" {
			digest = doc.SnapshotSHA256
		}
		if onDisk {
			snapshot, err := r.snapshotPath(record, doc.Path)
			if err != nil {
				return "", err
			}
			body, err := os.ReadFile(snapshot)
			if err != nil {
				return "", fmt.Errorf("cannot read the page copy of %s: %w", doc.Path, err)
			}
			digest = fmt.Sprintf("%x", sha256.Sum256(body))
		}
		lines = append(lines, fmt.Sprintf("%s\x00%s\n", doc.Path, digest))
	}
	slices.Sort(lines)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(lines, "")))), nil
}

// snapshotsIntact checks that the page copies are still the ones the service opened the review with.
func (r *DocumentReviews) snapshotsIntact(ctx context.Context, record domain.DocumentReview) error {
	opened, err := r.d.Events.Find(ctx, record.ID, domain.ReviewOpened)
	if err != nil {
		return fmt.Errorf("cannot read the opened record of review %s: %w", record.ID, err)
	}
	current, err := r.snapshotDigest(record, true)
	if err != nil {
		return err
	}
	if current != opened.SnapshotSHA256 {
		return fmt.Errorf("the page copies of review %s differ from the ones the service opened", record.ID)
	}
	return nil
}

// recordEquivalentHead binds the review to a newer commit whose reviewed files the service compared byte for byte.
func (r *DocumentReviews) recordEquivalentHead(ctx context.Context, record domain.DocumentReview, sha string) error {
	if r.d.Events == nil {
		return errNoReviewEvents
	}
	return r.d.Events.Add(ctx, domain.DocumentReviewEvent{
		ReviewID: record.ID, Kind: domain.ReviewEquivalentHead, IssueKey: record.IssueKey, Repo: record.Repo, SHA: sha,
		ContentSHA256: record.ContentSHA256(), CreatedAt: time.Now().UTC(),
	})
}

// coversHead checks that the review's approval covers head: its own commit, or a newer one the service bound to it.
func (r *DocumentReviews) coversHead(ctx context.Context, record domain.DocumentReview, head string) error {
	if head == record.SHA {
		return nil
	}
	if r.d.Events == nil {
		return errNoReviewEvents
	}
	event, err := r.d.Events.FindEquivalentHead(ctx, record.ID, head)
	if errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("the service never compared the documents of %s with review %s", head, record.ID)
	}
	if err != nil {
		return err
	}
	if !event.Matches(record, head) {
		return fmt.Errorf("review %s differs from the content the service bound to %s", record.ID, head)
	}
	return nil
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
		if err := r.snapshotsIntact(ctx, record); err != nil {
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
