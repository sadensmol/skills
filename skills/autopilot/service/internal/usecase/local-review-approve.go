package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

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

func (r *DocumentReviews) ApproveLocalInThread(ctx context.Context, key domain.IssueKey, d ThreadApprovalData) (domain.DocumentReview, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d.SHA == "" || d.MessageTS == "" {
		return domain.DocumentReview{}, errors.New("thread approval requires the exact local commit SHA and the owner's message ts")
	}
	sent, err := slackTime(d.MessageTS)
	if err != nil {
		return domain.DocumentReview{}, err
	}
	run, repo, checkout, sha, err := r.localTarget(ctx, key, d.Repo, d.SHA)
	if err != nil {
		return domain.DocumentReview{}, err
	}
	current, err := r.store.Current(key, d.Repo)
	if err != nil {
		return domain.DocumentReview{}, fmt.Errorf("thread approval requires an opened local review: %w", err)
	}
	if !current.Local || len(current.Documents) != 1 {
		return domain.DocumentReview{}, errors.New("thread approval requires an opened local review")
	}
	if current.SHA != sha && !slices.Contains(current.EquivalentHeads, sha) {
		return domain.DocumentReview{}, errors.New("the local review was opened for another commit; open the review for this head first")
	}
	draft, err := readLocalReviewDraft(ctx, repo, checkout, sha, current.Documents[0].Path)
	if err != nil {
		return domain.DocumentReview{}, err
	}
	if !draft.matches(current) {
		return domain.DocumentReview{}, errors.New("the local draft or images changed after the review opened; the owner must review this version")
	}
	opened, err := os.Stat(current.Documents[0].Snapshot)
	if err != nil {
		return domain.DocumentReview{}, fmt.Errorf("cannot read when the local review opened: %w", err)
	}
	if !sent.After(opened.ModTime()) {
		return domain.DocumentReview{}, errors.New("the owner's message predates the local review")
	}
	if d.MessageTS == run.ThreadTS {
		return domain.DocumentReview{}, errors.New("the owner's message must be a reply in the run thread")
	}
	message, err := r.d.Slack.Reply(ctx, run.ChannelID, run.ThreadTS, d.MessageTS)
	if err != nil {
		return domain.DocumentReview{}, fmt.Errorf("cannot find the owner's reply in the run thread: %w", err)
	}
	if message.ThreadTS != run.ThreadTS {
		return domain.DocumentReview{}, errors.New("the owner's message must be a reply in the run thread")
	}
	if message.UserID == "" || message.BotID != "" {
		return domain.DocumentReview{}, errors.New("a thread approval must come from a person, not a bot")
	}
	current.Decision, current.Feedback, current.ChatApproval = "approved", fmt.Sprintf("owner approved in the Slack thread at %s", d.MessageTS), d.MessageTS
	if err := r.store.Save(current, false); err != nil {
		return domain.DocumentReview{}, err
	}
	if live := r.live[current.ID]; live != nil {
		live.record = current
	}
	return current, nil
}
