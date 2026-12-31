package usecase

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	linkReplacedState    = "Link replaced: use the newest review link"
	outdatedState        = "This version is outdated; use the newest review link"
	draftChangedState    = "The draft changed after this link; wait for the new review link"
	unrecordedState      = "The service did not open this version; wait for the new review link"
	runEndedState        = "Run ended; review closed"
	changesRequestedLine = "Changes requested. Write what to change in this thread; the run reworks the draft from your reply and the saved page comments."
)

// closeState is the line that replaces the buttons of a review message.
func closeState(record domain.DocumentReview) string {
	switch {
	case record.Decision == "approved" && record.DecidedIn == "slack":
		return fmt.Sprintf("Approved by <@%s> for %s", record.DecidedBy, shortSHA(record.SHA))
	case record.Decision == "approved" && record.DecidedIn == "thread":
		return fmt.Sprintf("Approved by <@%s> in this thread for %s", record.DecidedBy, shortSHA(record.SHA))
	case record.Decision == "approved":
		return "Approved on the review page"
	case record.Decision == "annotated" && record.DecidedIn == "slack":
		return fmt.Sprintf("Changes requested by <@%s>", record.DecidedBy)
	case record.Decision == "annotated":
		return "Changes requested on the review page"
	case record.Decision == "ended":
		return runEndedState
	case record.AwaitsDecision():
		return outdatedState
	}
	return "This review is closed"
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// Decide records an Approve or Request changes click on a local review message. Only the current, undecided review
// of an active run in the channel of the click counts, and Approve only while the committed draft is the reviewed
// one; any other click records nothing.
func (r *DocumentReviews) Decide(ctx context.Context, c controllerslack.ReviewClick) error {
	if uuid.Validate(c.ReviewID) != nil {
		log.Info().Ctx(ctx).Msgf("ignored a review click of %s on unknown review %q", c.UserID, c.ReviewID)
		return nil
	}
	run, err := r.d.Runs.FindByKey(ctx, domain.IssueKey(c.IssueKey))
	if errors.Is(err, domain.ErrNotFound) {
		log.Info().Ctx(ctx).Msgf("ignored a review click of %s on unknown run %s", c.UserID, c.IssueKey)
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot find the run of review click %s: %w", c.IssueKey, err)
	}
	if !run.EndedAt.IsZero() || run.ChannelID != c.ChannelID {
		log.Info().Ctx(ctx).Msgf("ignored a review click of %s on run %s from channel %s", c.UserID, c.IssueKey, c.ChannelID)
		return nil
	}
	r.mu.Lock()
	record, refusal, live, err := r.recordClick(ctx, run, c)
	r.mu.Unlock()
	if err != nil || record.ID == "" {
		return err
	}
	if refusal != "" {
		log.Info().Ctx(ctx).Msgf("refused a review click of %s on %s: %s", c.UserID, record.ID, refusal)
		if c.MessageTS == "" {
			return nil
		}
		return r.d.Slack.CloseCard(ctx, slackpost.CardLocation{ChannelID: run.ChannelID, ThreadTS: run.ThreadTS, TS: c.MessageTS}, refusal)
	}
	log.Info().Ctx(ctx).Msgf("review %s of %s %s by %s in Slack", record.ID, record.IssueKey, record.Decision, c.UserID)
	if live != nil {
		select {
		case <-live.done:
		case <-ctx.Done():
			return fmt.Errorf("cannot close the decided review page: %w", ctx.Err())
		}
	}
	if !c.Approve {
		if err := r.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, changesRequestedLine); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot ask for the requested changes of %s", record.IssueKey)
		}
	}
	if !slices.Contains(record.Messages, c.MessageTS) && c.MessageTS != "" {
		record.Messages = append(record.Messages, c.MessageTS)
	}
	if err := r.closeButtons(ctx, record); err != nil {
		logButtonsKept(ctx, err, record.IssueKey)
	}
	return r.Deliver(ctx)
}

// recordClick checks a click and records its decision; the caller holds the lock. A record with no id means the
// click is not for this service; a refusal names why the clicked message loses its buttons.
func (r *DocumentReviews) recordClick(ctx context.Context, run domain.Run, c controllerslack.ReviewClick) (domain.DocumentReview, string, *liveDocumentReview, error) {
	record, err := r.store.Find(c.ReviewID)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.DocumentReview{}, "", nil, nil
	}
	if err != nil {
		return domain.DocumentReview{}, "", nil, err
	}
	if record.IssueKey != run.IssueKey || !record.Local {
		return domain.DocumentReview{}, "", nil, nil
	}
	current, err := r.store.Current(record.IssueKey, record.Repo)
	if err != nil {
		return domain.DocumentReview{}, "", nil, err
	}
	if current.ID != record.ID {
		return record, outdatedState, nil, nil
	}
	if !record.AwaitsDecision() {
		return record, closeState(record), nil, nil
	}
	if c.Approve && r.draftChanged(ctx, record) {
		return record, draftChangedState, nil, nil
	}
	if c.Approve {
		if err := r.recordApproval(ctx, record, domain.ApprovedByButton, c.UserID); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot record the Approve click of %s on review %s", c.UserID, record.ID)
			return record, unrecordedState, nil, nil
		}
	}
	live := r.live[record.ID]
	if live != nil {
		if err := live.session.SaveDraft(ctx); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot save the page comments of review %s", record.ID)
		}
		live.end = endDecided
		live.cancel()
	}
	record.Decision, record.Feedback = "approved", fmt.Sprintf("Approved in Slack by <@%s>", c.UserID)
	if !c.Approve {
		record.Decision = "annotated"
		record.Feedback = fmt.Sprintf("Changes requested in Slack by <@%s>; the unsent page comments are in %s/draft.json, and the person writes the changes in the run thread", c.UserID, record.Dir)
	}
	record.DecidedBy, record.DecidedAt, record.DecidedIn = c.UserID, time.Now().UTC(), "slack"
	record.Delivered = false
	if err := r.keep(record); err != nil {
		return domain.DocumentReview{}, "", nil, err
	}
	return record, "", live, nil
}

// draftChanged reports whether the committed draft or the reviewer's copy differs from the reviewed bytes.
func (r *DocumentReviews) draftChanged(ctx context.Context, record domain.DocumentReview) bool {
	_, _, checkout, head, err := r.localTarget(ctx, record.IssueKey, record.Repo, "")
	if err != nil {
		log.Info().Ctx(ctx).Err(err).Msgf("cannot verify the reviewed draft of %s", record.IssueKey)
		return true
	}
	for _, doc := range append(append([]domain.ReviewedDocument{}, record.Documents...), record.Assets...) {
		source, err := readLocalReviewSource(ctx, checkout, head, doc.Path)
		if err != nil || source.digest != doc.SHA256 {
			return true
		}
		snapshot, err := os.ReadFile(doc.Snapshot)
		expected := doc.SHA256
		if doc.SnapshotSHA256 != "" {
			expected = doc.SnapshotSHA256
		}
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(snapshot)) != expected {
			return true
		}
	}
	return false
}

// Prompt answers a person's reply in a run thread with the review buttons while a local review of the run waits;
// it is true when it posted. A reply gets one answer, also when Slack delivers it again.
func (r *DocumentReviews) Prompt(ctx context.Context, run domain.Run, replyTS string) (bool, error) {
	if !run.EndedAt.IsZero() {
		return false, nil
	}
	project, err := runProject(r.d.Registry, run)
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	posted := false
	for _, repo := range project.Repos {
		if repo.Review.Mode != "local" {
			continue
		}
		record, err := r.store.Current(run.IssueKey, repo.Name)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return posted, err
		}
		if !record.AwaitsDecision() || slices.Contains(record.PromptedReplies, replyTS) || r.recorded(ctx, record, domain.ReviewOpened) != nil {
			continue
		}
		ts, err := r.d.Slack.ReviewCard(ctx, run.ChannelID, run.ThreadTS, slackpost.ReviewCard{
			IssueKey: string(record.IssueKey), ReviewID: record.ID,
			Text: fmt.Sprintf("Approve this version?\nReview the draft at %s\nReviewed commit: %s", record.URL, record.SHA),
		})
		if err != nil {
			return posted, fmt.Errorf("cannot answer the reply with the review buttons: %w", err)
		}
		record.Messages = append(record.Messages, ts)
		record.PromptedReplies = append(record.PromptedReplies, replyTS)
		if err := r.keep(record); err != nil {
			return posted, err
		}
		posted = true
	}
	return posted, nil
}

// logButtonsKept logs review buttons that stay open; a held close only waits for its pause, so it is not a warning.
func logButtonsKept(ctx context.Context, err error, key domain.IssueKey) {
	if errors.Is(err, ErrCardCloseHeld) {
		log.Debug().Ctx(ctx).Err(err).Msgf("the review buttons of %s wait for their close retry", key)
		return
	}
	log.Warn().Ctx(ctx).Err(err).Msgf("the review buttons of %s stay until the next retry", key)
}

// closeButtons removes the buttons of every message of a review that still has them, and marks the review closed
// once all are gone. A message that lost its buttons is never closed again, so one held message cannot make the
// others be rewritten on every retry.
func (r *DocumentReviews) closeButtons(ctx context.Context, record domain.DocumentReview) error {
	run, err := r.d.Runs.FindByKey(ctx, record.IssueKey)
	if err != nil {
		return fmt.Errorf("cannot find the run of the review buttons: %w", err)
	}
	state := closeState(record)
	var closed []string
	var firstErr error
	for _, ts := range record.Messages {
		if slices.Contains(record.ClosedMessages, ts) {
			continue
		}
		if err := r.d.Slack.CloseCard(ctx, slackpost.CardLocation{ChannelID: run.ChannelID, ThreadTS: run.ThreadTS, TS: ts}, state); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("cannot remove the buttons of review message %s: %w", ts, err)
			}
			continue
		}
		closed = append(closed, ts)
	}
	if firstErr != nil && len(closed) == 0 {
		return firstErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stored, err := r.store.Find(record.ID)
	if err != nil {
		return err
	}
	if stored.Decision != record.Decision {
		return firstErr
	}
	for _, ts := range closed {
		if slices.Contains(stored.Messages, ts) && !slices.Contains(stored.ClosedMessages, ts) {
			stored.ClosedMessages = append(stored.ClosedMessages, ts)
		}
	}
	stored.ButtonsClosed = !slices.ContainsFunc(stored.Messages, func(ts string) bool { return !slices.Contains(stored.ClosedMessages, ts) })
	if err := r.keep(stored); err != nil {
		return err
	}
	return firstErr
}

// maintain closes the reviews of ended runs, opens again an open local review that has no page, and retries the
// removal of buttons that must go.
func (r *DocumentReviews) maintain(ctx context.Context) {
	records, err := r.store.All()
	if err != nil {
		log.Warn().Err(err).Msg("cannot list the document reviews")
		return
	}
	for _, record := range records {
		if !record.Local || (record.ButtonsClosed || len(record.Messages) == 0) && record.Decision != "open" && record.Decision != "starting" {
			continue
		}
		run, err := r.d.Runs.FindByKey(ctx, record.IssueKey)
		if err != nil {
			log.Warn().Err(err).Msgf("cannot find the run of review %s", record.ID)
			continue
		}
		current, err := r.store.Current(record.IssueKey, record.Repo)
		if err != nil {
			log.Warn().Err(err).Msgf("cannot read the current review of %s", record.IssueKey)
			continue
		}
		switch {
		case !run.EndedAt.IsZero():
			record = r.endReview(ctx, record)
		case current.ID == record.ID && (record.Decision == "open" || record.Decision == "starting"):
			r.relaunch(ctx, run, record)
			continue
		case current.ID == record.ID && record.Decision == "dismissed":
			continue
		}
		if !record.ButtonsClosed && len(record.Messages) > 0 {
			if err := r.closeButtons(ctx, record); err != nil {
				logButtonsKept(ctx, err, record.IssueKey)
			}
		}
	}
}

// endReview stops the page of a review whose run ended; an undecided review ends with no decision.
func (r *DocumentReviews) endReview(ctx context.Context, record domain.DocumentReview) domain.DocumentReview {
	r.mu.Lock()
	live := r.live[record.ID]
	if live != nil {
		if err := live.session.SaveDraft(ctx); err != nil {
			log.Warn().Err(err).Msgf("cannot save the page comments of review %s", record.ID)
		}
		live.end = endRunEnded
		live.cancel()
	}
	stored, err := r.store.Find(record.ID)
	if err == nil {
		record = stored
	}
	if slices.Contains([]string{"open", "starting", "dismissed"}, record.Decision) {
		record.Decision, record.Feedback = "ended", "the run ended before a decision"
		record.Delivered, record.StatusReported = true, true
		if err := r.keep(record); err != nil {
			log.Error().Err(err).Msgf("cannot record the end of review %s", record.ID)
		}
	}
	r.mu.Unlock()
	if live != nil {
		select {
		case <-live.done:
		case <-ctx.Done():
		}
	}
	return record
}

// relaunch opens an open local review again when it has no page, as after a service restart: its link is posted once.
func (r *DocumentReviews) relaunch(ctx context.Context, run domain.Run, record domain.DocumentReview) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live[record.ID] != nil || time.Now().Before(r.retryAt[record.ID]) {
		return
	}
	err := r.recorded(ctx, record, domain.ReviewOpened)
	if err == nil {
		err = r.snapshotsIntact(ctx, record)
	}
	if err != nil {
		// the run waits for a decision, so it learns that the review must start again for the same commit
		log.Info().Err(err).Msgf("review %s is not opened again; the run starts a new review", record.ID)
		record.Decision, record.Feedback, record.Delivered = reviewInterrupted, "the service cannot verify that it opened this review; start a new review of the same commit", false
		if err := r.keep(record); err != nil {
			log.Warn().Err(err).Msgf("cannot mark review %s interrupted; the service tries again", record.ID)
		}
		return
	}
	project, err := runProject(r.d.Registry, run)
	if err != nil {
		log.Warn().Err(err).Msgf("cannot open review %s again", record.ID)
		return
	}
	repo, ok := project.Repo(record.Repo)
	if !ok {
		log.Warn().Msgf("cannot open review %s again: repo %s left the project", record.ID, record.Repo)
		return
	}
	var documents []string
	for _, doc := range record.Documents {
		snapshot, err := r.snapshotPath(record, doc.Path)
		if err != nil {
			log.Warn().Err(err).Msgf("review %s is not opened again", record.ID)
			return
		}
		documents = append(documents, snapshot)
	}
	if _, err := r.launch(ctx, documentReviewLaunch{run: run, repo: repo, record: record, documents: documents, relaunch: true}); err != nil {
		log.Warn().Err(err).Msgf("cannot open review %s again; the service tries again", record.ID)
		r.retryAt[record.ID] = time.Now().Add(relaunchPause)
		return
	}
	delete(r.retryAt, record.ID)
}
