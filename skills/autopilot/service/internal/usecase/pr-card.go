package usecase

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	prCardMerging = "Merging…"
	// prCardConflict is the state of a card whose Merge click met a conflict with the base branch.
	prCardConflict = "Merging once the run resolves the conflict with the base branch…"
	prCardMerged  = "Merged."
	prCardClosed  = "Closed without a merge."
	// prCardReplaced is the state of a card that a rework replaced.
	prCardReplaced = "Replaced by a newer version below."
)

// IPRCardSlack redraws a posted PR card.
type IPRCardSlack interface {
	UpdatePRCard(ctx context.Context, channelID, ts string, c slackpost.PRCard) error
}

type IPRCardRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
}

type prCards struct {
	slack     IPRCardSlack
	ownerID   string
	testPages TestPages
	runs IPRCardRuns
	gh IPROpenGit
}

func (c prCards) redraw(ctx context.Context, run domain.Run, repo domain.RunRepo, state, testApp string) {
	if err := c.update(ctx, run, repo, state, testApp); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot redraw the PR card of %s in run %s", repo.PRURL, run.IssueKey)
	}
}

func (c prCards) update(ctx context.Context, run domain.Run, repo domain.RunRepo, state, testApp string) error {
	if repo.PRCard.TS == "" || repo.PRCard.Text == "" {
		return nil
	}
	if state == "" && c.runs != nil {
		current, err := c.runs.FindByKey(ctx, run.IssueKey)
		if err != nil {
			return fmt.Errorf("cannot verify the run before redrawing its PR controls: %w", err)
		}
		run = current
	}
	switch {
	case !run.EndedAt.IsZero():
		state = "Run ended."
	case repo.Watch.State == prMerged:
		state = prCardMerged
	case repo.Watch.State == prClosed:
		state = prCardClosed
	}
	if state == "" && c.gh != nil {
		pr, err := c.gh.View(ctx, repo.PRURL)
		if err != nil {
			return fmt.Errorf("cannot verify the PR before redrawing its controls: %w", err)
		}
		switch strings.ToLower(pr.State) {
		case prOpen:
		case prMerged:
			state = prCardMerged
		case prClosed:
			state = prCardClosed
		default:
			return fmt.Errorf("cannot redraw controls for an unknown PR state")
		}
	}
	card := slackpost.PRCard{IssueKey: string(run.IssueKey), PRURL: repo.PRURL, Repo: repo.Repo, UserID: c.ownerID, Text: repo.PRCard.Text,
		State: state, TestURL: c.testPages.URL(run, repo.Repo), TestApp: testApp}
	if err := c.slack.UpdatePRCard(ctx, run.ChannelID, repo.PRCard.TS, card); err != nil {
		return err
	}
	return nil
}
