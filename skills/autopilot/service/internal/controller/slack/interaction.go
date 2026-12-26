package controllerslack

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/slack-go/slack"

	"github.com/sadensmol/autopilot/internal/slackpost"
)

// BlockActions takes a button click after the ack; a click of any person in a served channel counts: only people
// with access to the channel see its buttons.
func (h *Handler) BlockActions(ctx context.Context, cb slack.InteractionCallback) {
	if cb.User.ID == "" || !h.served(cb.Channel.ID) {
		log.Ctx(ctx).Info().Msgf("ignored a click of user %s in %s", cb.User.ID, cb.Channel.ID)
		return
	}
	for _, action := range cb.ActionCallback.BlockActions {
		if action == nil || action.Value == "" {
			continue
		}
		log.Ctx(ctx).Info().Msgf("user %s clicked %s on %q in %s", cb.User.ID, action.ActionID, action.Value, cb.Channel.ID)
		switch action.ActionID {
		case slackpost.CancelAction:
			click := CancelClick{IssueKey: action.Value, ChannelID: cb.Channel.ID, MessageTS: cb.Message.Timestamp}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.canceller.Cancel(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot cancel %s", click.IssueKey)
				}
			})
		case slackpost.MergeAction:
			key, prURL, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := MergeClick{IssueKey: key, PRURL: prURL, ChannelID: cb.Channel.ID, MessageTS: cb.Message.Timestamp}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.merger.Merge(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot merge %s of %s", click.PRURL, click.IssueKey)
				}
			})
		case slackpost.TestAction:
			key, prURL, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := TestClick{IssueKey: key, PRURL: prURL, ChannelID: cb.Channel.ID}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.tester.Test(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot test %s of %s", click.PRURL, click.IssueKey)
				}
			})
		case slackpost.ReplaceTestAction:
			key, prURL, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := TestClick{IssueKey: key, PRURL: prURL, ChannelID: cb.Channel.ID}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.tester.ReplaceClick(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot replace the running test with %s of %s", click.PRURL, click.IssueKey)
				}
			})
		case slackpost.ReplaceMainTestAction:
			threadTS, repo, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := ReplaceMainTestClick{ThreadTS: threadTS, Repo: repo, ChannelID: cb.Channel.ID}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.intake.ReplaceMainTest(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot replace the running test with the default branch test of %s in thread %s", click.Repo, click.ThreadTS)
				}
			})
		case slackpost.StartMainTestAction:
			threadTS, repo, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := ReplaceMainTestClick{ThreadTS: threadTS, Repo: repo, ChannelID: cb.Channel.ID}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.intake.StartMainTest(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot start the default branch test of %s in thread %s", click.Repo, click.ThreadTS)
				}
			})
		case slackpost.StopTestAction:
			key, repo, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := StopTestClick{IssueKey: key, Repo: repo, ChannelID: cb.Channel.ID}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.tester.StopClick(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot stop the test of %s in %s", click.Repo, click.IssueKey)
				}
			})
		case slackpost.FixBugsAction, slackpost.CancelBugsAction:
			threadTS, key, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := BugClick{ThreadTS: threadTS, IssueKey: key, ChannelID: cb.Channel.ID, MessageTS: cb.Message.Timestamp, CardText: cb.Message.Text}
			act, name := h.intake.FixBugs, "fix"
			if action.ActionID == slackpost.CancelBugsAction {
				act, name = h.intake.CancelBugs, "cancel"
			}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := act(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot %s the bugs of %s in thread %s", name, click.IssueKey, click.ThreadTS)
				}
			})
		case slackpost.BoardMergeAction:
			key, prURL, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := BoardMergeClick{IssueKey: key, PRURL: prURL, Row: boardRow(cb, action)}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.board.MergeClick(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot merge %s of %s from the status board", click.PRURL, click.IssueKey)
				}
			})
		case slackpost.BoardStopTestAction, slackpost.BoardStopMainTestAction:
			owner, repo, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := BoardStopTestClick{IssueKey: owner, Repo: repo, Row: boardRow(cb, action)}
			if action.ActionID == slackpost.BoardStopMainTestAction {
				click = BoardStopTestClick{ThreadTS: owner, Repo: repo, Row: boardRow(cb, action)}
			}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.board.StopTestClick(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot stop the test of %s from the status board", click.Repo)
				}
			})
		case slackpost.LocalReviewApproveAction, slackpost.LocalReviewChangesAction:
			key, reviewID, ok := strings.Cut(action.Value, " ")
			if !ok || reviewID == "" || h.reviewer == nil {
				continue
			}
			click := ReviewClick{IssueKey: key, ReviewID: reviewID, UserID: cb.User.ID, ChannelID: cb.Channel.ID, MessageTS: cb.Message.Timestamp,
				Approve: action.ActionID == slackpost.LocalReviewApproveAction}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.reviewer.Decide(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot record the review click of %s on %s", click.UserID, click.IssueKey)
				}
			})
		case slackpost.StopMainTestAction:
			threadTS, repo, ok := strings.Cut(action.Value, " ")
			if !ok {
				continue
			}
			click := StopMainTestClick{ThreadTS: threadTS, Repo: repo, ChannelID: cb.Channel.ID, MessageTS: cb.Message.Timestamp, CardText: cb.Message.Text}
			h.pending.Go(func() {
				workCtx, cancel := context.WithTimeout(h.background, workTimeout)
				defer cancel()
				if err := h.tester.StopMainClick(workCtx, click); err != nil {
					log.Ctx(workCtx).Error().Err(err).Msgf("cannot stop the default branch test of %s in thread %s", click.Repo, click.ThreadTS)
				}
			})
		}
	}
}

// boardRow is the row of the clicked button: the board message and the block that holds the button.
func boardRow(cb slack.InteractionCallback, action *slack.BlockAction) slackpost.BoardRow {
	return slackpost.BoardRow{
		ChannelID: cb.Channel.ID,
		TS:        cb.Message.Timestamp,
		ThreadTS:  cb.Message.ThreadTimestamp,
		Text:      cb.Message.Text,
		Blocks:    cb.Message.Blocks.BlockSet,
		BlockID:   action.BlockID,
	}
}
