package usecase

import (
	"context"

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

// prCards redraws the posted PR card of a repo. The card is only a view, so a failure is logged, never returned.
type prCards struct {
	slack     IPRCardSlack
	ownerID   string
	testPages TestPages
}

// redraw draws the card at repo.PRCard.TS again with its stored text: the state line in place of the buttons, or
// the buttons back when state is empty. testApp, when set, is the running test of the PR, which the buttons show
// with Open app and Stop test. A card posted before its text was stored is left as it is.
func (c prCards) redraw(ctx context.Context, run domain.Run, repo domain.RunRepo, state, testApp string) {
	if repo.PRCard.TS == "" || repo.PRCard.Text == "" {
		return
	}
	card := slackpost.PRCard{IssueKey: string(run.IssueKey), PRURL: repo.PRURL, Repo: repo.Repo, UserID: c.ownerID, Text: repo.PRCard.Text,
		State: state, TestURL: c.testPages.URL(run, repo.Repo), TestApp: testApp}
	if err := c.slack.UpdatePRCard(ctx, run.ChannelID, repo.PRCard.TS, card); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot redraw the PR card of %s in run %s", repo.PRURL, run.IssueKey)
	}
}
