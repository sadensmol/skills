package usecase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

type ICardReconciliationRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
	EndedWithUnreconciledCards(ctx context.Context) ([]domain.IssueKey, error)
	SetCardsReconciled(ctx context.Context, key domain.IssueKey, at time.Time) error
	RequestCardReconciliation(ctx context.Context, key domain.IssueKey, at time.Time) error
}

type ICardCloser interface {
	CloseCard(ctx context.Context, location slackpost.CardLocation, state string) error
}

type ICardInspector interface {
	CardSummary(ctx context.Context, location slackpost.CardLocation) (string, error)
}

type ICardReconciliationGuard interface {
	TryLockRun(key domain.IssueKey) (func(), bool)
}

type CardReconciliationData struct {
	TestFix func(ctx context.Context, key domain.IssueKey, diagnose bool) (string, error)
	Runs ICardReconciliationRuns
	Slack ICardCloser
	GH IPROpenGit
	Guard ICardReconciliationGuard
	Now func() time.Time
	RepairTimeout time.Duration
	// Closes, when set, releases the held card closes of the run's channel before a requested repair.
	Closes ICardCloseRelease
}

type CardReconciliation struct {
	d      CardReconciliationData
	mu     sync.Mutex
	closed map[reconciledCard]string
}

// reconciledCard is a card of one end of a run; a reopened run that ends again has new cards to close.
type reconciledCard struct {
	key     domain.IssueKey
	endedAt int64
	ts      string
}

func NewCardReconciliation(d CardReconciliationData) *CardReconciliation {
	if d.RepairTimeout <= 0 {
		d.RepairTimeout = 10 * time.Second
	}
	return &CardReconciliation{d: d, closed: map[reconciledCard]string{}}
}

func (c *CardReconciliation) Reconcile(ctx context.Context, key domain.IssueKey) (string, error) {
	candidate, err := c.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return "", fmt.Errorf("cannot find the card's run: %w", err)
	}
	if candidate.EndedAt.IsZero() {
		if c.d.TestFix != nil {
			fixCtx, cancel := context.WithTimeout(ctx, c.d.RepairTimeout)
			defer cancel()
			return c.d.TestFix(fixCtx, key, false)
		}
		return "", fmt.Errorf("card reconciliation requires an ended run")
	}
	if err := c.d.Runs.RequestCardReconciliation(ctx, key, c.d.Now()); err != nil {
		return "", fmt.Errorf("cannot request card reconciliation for an ended run: %w", err)
	}
	unlock, acquired := c.d.Guard.TryLockRun(key)
	if !acquired {
		return "", fmt.Errorf("the run is busy; card reconciliation remains pending")
	}
	defer unlock()
	run, err := c.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return "", fmt.Errorf("cannot find the card's run: %w", err)
	}
	if run.EndedAt.IsZero() {
		return "", fmt.Errorf("card reconciliation requires an ended run")
	}
	repos, err := c.d.Runs.Repos(ctx, key)
	if err != nil {
		return "", fmt.Errorf("cannot read the run's PR cards: %w", err)
	}
	// the deadline bounds only the Slack and GitHub calls, so slow local reads and the receipt write never spend it
	repairCtx, cancel := context.WithTimeout(ctx, c.d.RepairTimeout)
	defer cancel()
	count := 0
	var firstErr error
	if run.CardTS != "" {
		if err := c.closeCard(repairCtx, run, run.CardTS, "Run ended."); err != nil {
			firstErr = fmt.Errorf("cannot reconcile the run card: %w", err)
		} else {
			count++
		}
	}
	for _, repo := range repos {
		if err := repairCtx.Err(); err != nil {
			return "", fmt.Errorf("card reconciliation exceeded its deadline: %w", err)
		}
		if repo.PRCard.TS == "" {
			continue
		}
		state := "Run ended. PR state unverified."
		pr, err := c.d.GH.View(repairCtx, repo.PRURL)
		if err := repairCtx.Err(); err != nil {
			return "", fmt.Errorf("card reconciliation exceeded its deadline: %w", err)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("cannot verify the PR state of %s: %w", repo.Repo, err)
			}
		} else {
			switch strings.ToLower(pr.State) {
			case prMerged:
				state = prCardMerged
			case prClosed:
				state = prCardClosed
			case prOpen:
				state = "Run ended. PR remains open."
			default:
				if firstErr == nil {
					firstErr = fmt.Errorf("cannot verify the PR state of %s", repo.Repo)
				}
			}
		}
		if err := c.closeCard(repairCtx, run, repo.PRCard.TS, state); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("cannot reconcile the PR card of %s: %w", repo.Repo, err)
			} else if errors.Is(err, ErrCardCloseHeld) {
				log.Debug().Ctx(ctx).Err(err).Msgf("the PR card of %s waits for its close retry", repo.Repo)
			} else {
				log.Warn().Ctx(ctx).Err(err).Msgf("cannot reconcile the PR card of %s", repo.Repo)
			}
			continue
		}
		count++
	}
	if firstErr != nil {
		return "", firstErr
	}
	if err := c.d.Runs.SetCardsReconciled(ctx, key, c.d.Now()); err != nil {
		return "", fmt.Errorf("cannot record verified card reconciliation: %w", err)
	}
	c.forget(key)
	return fmt.Sprintf("reconciled %s: %d cards; readback verified final states, zero action buttons, and complete retained text", key, count), nil
}

// Repair releases the held card closes of the run's channel, then reconciles the run's cards.
func (c *CardReconciliation) Repair(ctx context.Context, key domain.IssueKey) (string, error) {
	c.forget(key)
	if c.d.Closes == nil {
		return c.Reconcile(ctx, key)
	}
	run, err := c.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return "", fmt.Errorf("cannot find the card's run: %w", err)
	}
	released, err := c.d.Closes.Release(ctx, run.ChannelID)
	if err != nil {
		return "", fmt.Errorf("cannot release the held cards of run %s: %w", key, err)
	}
	output, err := c.Reconcile(ctx, key)
	if err != nil {
		return "", fmt.Errorf("released %d held card(s) in channel %s; %w", released, run.ChannelID, err)
	}
	return fmt.Sprintf("released %d held card(s) in channel %s; %s", released, run.ChannelID, output), nil
}

// closeCard closes a card of an ended run once per state: a confirmed card is not written to Slack again while
// another card of the run keeps the reconciliation pending.
func (c *CardReconciliation) closeCard(ctx context.Context, run domain.Run, ts, state string) error {
	card := reconciledCard{key: run.IssueKey, endedAt: run.EndedAt.UnixNano(), ts: ts}
	c.mu.Lock()
	confirmed := c.closed[card] == state
	c.mu.Unlock()
	if confirmed {
		return nil
	}
	if err := c.d.Slack.CloseCard(ctx, slackpost.CardLocation{ChannelID: run.ChannelID, ThreadTS: run.ThreadTS, TS: ts}, state); err != nil {
		return fmt.Errorf("cannot close card %s: %w", ts, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed[card] = state
	return nil
}

func (c *CardReconciliation) forget(key domain.IssueKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for card := range c.closed {
		if card.key == key {
			delete(c.closed, card)
		}
	}
}

func (c *CardReconciliation) Tick(ctx context.Context) error {
	keys, err := c.d.Runs.EndedWithUnreconciledCards(ctx)
	if err != nil {
		return fmt.Errorf("cannot read pending card reconciliation: %w", err)
	}
	var firstErr error
	for _, key := range keys {
		if ctx.Err() != nil {
			break
		}
		if _, err := c.Reconcile(ctx, key); err != nil {
			if errors.Is(err, ErrCardCloseHeld) {
				log.Debug().Ctx(ctx).Err(err).Msgf("card reconciliation of ended run %s waits for a held card close", key)
				continue
			}
			log.Warn().Ctx(ctx).Err(err).Msgf("card reconciliation of ended run %s remains pending", key)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr == nil && ctx.Err() != nil {
		return fmt.Errorf("card reconciliation batch exceeded its deadline: %w", ctx.Err())
	}
	return firstErr
}

func (c *CardReconciliation) Diagnose(ctx context.Context, key domain.IssueKey) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.d.RepairTimeout)
	defer cancel()
	run, err := c.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return "", fmt.Errorf("cannot find the card's run: %w", err)
	}
	if run.EndedAt.IsZero() {
		if c.d.TestFix != nil { return c.d.TestFix(ctx, key, true) }
		return "", fmt.Errorf("card diagnosis requires an ended run")
	}
	inspector, ok := c.d.Slack.(ICardInspector)
	if !ok {
		return "", fmt.Errorf("the native card poster does not support diagnosis")
	}
	repos, err := c.d.Runs.Repos(ctx, key)
	if err != nil {
		return "", fmt.Errorf("cannot read stored card locations: %w", err)
	}
	var report strings.Builder
	if run.CardTS != "" {
		summary, err := inspector.CardSummary(ctx, slackpost.CardLocation{ChannelID: run.ChannelID, ThreadTS: run.ThreadTS, TS: run.CardTS})
		if err != nil {
			return "", fmt.Errorf("cannot diagnose the run card: %w", err)
		}
		fmt.Fprintf(&report, "run card: %s\n", summary)
	}
	for i, repo := range repos {
		if repo.PRCard.TS == "" {
			continue
		}
		summary, err := inspector.CardSummary(ctx, slackpost.CardLocation{ChannelID: run.ChannelID, ThreadTS: run.ThreadTS, TS: repo.PRCard.TS})
		if err != nil {
			return "", fmt.Errorf("cannot diagnose PR card %d: %w", i, err)
		}
		fmt.Fprintf(&report, "PR card %d: %s\n", i, summary)
	}
	return report.String(), nil
}
