package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ThreadApprovalData struct{ Repo, SHA, MessageTS string }

func slackTime(ts string) (time.Time, error) {
	seconds, micros, found := strings.Cut(ts, ".")
	sec, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil || !found || len(micros) != 6 {
		return time.Time{}, fmt.Errorf("invalid slack message ts %q", ts)
	}
	usec, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid slack message ts %q", ts)
	}
	return time.Unix(sec, usec*int64(time.Microsecond)), nil
}

// ApproveLocalInThread records the owner's explicit approval reply in the run thread for the unchanged reviewed draft.
// Like an Approve click, it ends the review page, removes the review buttons and tells the run.
func (r *DocumentReviews) ApproveLocalInThread(ctx context.Context, key domain.IssueKey, d ThreadApprovalData) (domain.DocumentReview, error) {
	r.mu.Lock()
	record, live, err := r.approveInThread(ctx, key, d)
	r.mu.Unlock()
	if err != nil {
		return domain.DocumentReview{}, err
	}
	if live != nil {
		select {
		case <-live.done:
		case <-ctx.Done():
			return record, fmt.Errorf("cannot close the approved review page: %w", ctx.Err())
		}
	}
	if err := r.closeButtons(ctx, record); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("the review buttons of %s stay until the next retry", record.IssueKey)
	}
	if err := r.Deliver(ctx); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("the thread approval of %s waits for the next delivery", record.IssueKey)
	}
	return record, nil
}

// approveInThread verifies and records a thread approval; the caller holds the lock. It returns the live page that
// the approval ends.
func (r *DocumentReviews) approveInThread(ctx context.Context, key domain.IssueKey, d ThreadApprovalData) (domain.DocumentReview, *liveDocumentReview, error) {
	if d.SHA == "" || d.MessageTS == "" {
		return domain.DocumentReview{}, nil, errors.New("thread approval requires the exact local commit SHA and the owner's message ts")
	}
	sent, err := slackTime(d.MessageTS)
	if err != nil {
		return domain.DocumentReview{}, nil, err
	}
	run, repo, checkout, sha, err := r.localTarget(ctx, key, d.Repo, d.SHA)
	if err != nil {
		return domain.DocumentReview{}, nil, err
	}
	current, err := r.store.Current(key, d.Repo)
	if err != nil {
		return domain.DocumentReview{}, nil, fmt.Errorf("thread approval requires an opened local review: %w", err)
	}
	if !current.Local || len(current.Documents) != 1 {
		return domain.DocumentReview{}, nil, errors.New("thread approval requires an opened local review")
	}
	if current.SHA != sha && !slices.Contains(current.EquivalentHeads, sha) {
		return domain.DocumentReview{}, nil, errors.New("the local review was opened for another commit; open the review for this head first")
	}
	draft, err := readLocalReviewDraft(ctx, repo, checkout, sha, current.Documents[0].Path)
	if err != nil {
		return domain.DocumentReview{}, nil, err
	}
	if !draft.matches(current) {
		return domain.DocumentReview{}, nil, errors.New("the local draft or images changed after the review opened; the owner must review this version")
	}
	if r.d.Events == nil {
		return domain.DocumentReview{}, nil, errNoReviewEvents
	}
	opened, err := r.d.Events.Find(ctx, current.ID, domain.ReviewOpened)
	if err != nil {
		return domain.DocumentReview{}, nil, fmt.Errorf("cannot read when the service opened the local review: %w", err)
	}
	if !sent.After(opened.CreatedAt) {
		return domain.DocumentReview{}, nil, errors.New("the owner's message predates the local review")
	}
	if d.MessageTS == run.ThreadTS {
		return domain.DocumentReview{}, nil, errors.New("the owner's message must be a reply in the run thread")
	}
	message, err := r.d.Slack.Reply(ctx, run.ChannelID, run.ThreadTS, d.MessageTS)
	if err != nil {
		return domain.DocumentReview{}, nil, fmt.Errorf("cannot find the owner's reply in the run thread: %w", err)
	}
	if message.ThreadTS != run.ThreadTS {
		return domain.DocumentReview{}, nil, errors.New("the owner's message must be a reply in the run thread")
	}
	if message.UserID == "" || message.BotID != "" {
		return domain.DocumentReview{}, nil, errors.New("a thread approval must come from a person, not a bot")
	}
	if err := r.recordApproval(ctx, current, domain.ApprovedInThread, d.MessageTS); err != nil {
		return domain.DocumentReview{}, nil, fmt.Errorf("cannot record the thread approval: %w", err)
	}
	live := r.live[current.ID]
	if live != nil {
		if err := live.session.SaveDraft(ctx); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot save the page comments of review %s", current.ID)
		}
		live.end = endDecided
		live.cancel()
	}
	current.Decision, current.Feedback, current.ChatApproval = "approved", fmt.Sprintf("owner approved in the Slack thread at %s", d.MessageTS), d.MessageTS
	current.DecidedBy, current.DecidedAt, current.DecidedIn = message.UserID, time.Now().UTC(), "thread"
	current.Delivered = false
	if err := r.keep(current); err != nil {
		return domain.DocumentReview{}, nil, err
	}
	return current, live, nil
}
