package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	prPhase = "pr"
	// statusWord is the owner's status command: a top-level message that is only status, with or without the app
	// mention.
	statusWord = "status"
	// boardMergeState is the row of a Merge click: the merge itself redraws the PR card, which tells how it went.
	boardMergeState = "Merge clicked: the PR card in the run's thread shows the result."
)

// IBoardRuns is the part of the run store that a status board uses.
type IBoardRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	ListActive(ctx context.Context) ([]domain.Run, error)
	Repos(ctx context.Context, key domain.IssueKey) ([]domain.RunRepo, error)
	Loops(ctx context.Context, key domain.IssueKey) (map[domain.Loop]int, error)
	PhaseMoves(ctx context.Context, product string) ([]domain.PhaseMove, error)
}

// IBoardWaits lists the issues that wait for other issues.
type IBoardWaits interface {
	ListOpen(ctx context.Context) ([]domain.Wait, error)
}

// IBoardSlack posts a status board, closes its clicked rows and links the threads of the runs.
type IBoardSlack interface {
	IStatusSlack
	Permalink(ctx context.Context, channelID, ts string) (string, error)
	Board(ctx context.Context, channelID, threadTS string, b slackpost.Board) error
	CloseBoardRow(ctx context.Context, r slackpost.BoardRow, state string) error
}

// IBoardLinear reads the title of a run's issue.
type IBoardLinear interface {
	IssueByKey(ctx context.Context, key string) (linear.Issue, error)
}

// IBoardTests reads and stops the test that runs on the device.
type IBoardTests interface {
	Running() (RunningTest, bool, error)
	Stop(ctx context.Context, key domain.IssueKey, repo string) (bool, error)
	StopMain(ctx context.Context, channelID, threadTS, repo string) (bool, error)
}

// IBoardMerger merges the PR of a run, as a Merge click on its PR card does.
type IBoardMerger interface {
	Merge(ctx context.Context, click controllerslack.MergeClick) error
}

type BoardData struct {
	Linear IBoardLinear
	Slack  IBoardSlack
	Runs   IBoardRuns
	Waits  IBoardWaits
	Asks   IOpenAsks
	Tests  IBoardTests
	Merger IBoardMerger
	Now    func() time.Time
}

// Board answers the owner's status command in a project channel with one message: the test that runs on the device
// with a Stop test button, each open PR with a Merge button, each other active run with what it does now, and each issue
// that waits. Every task shows about how long it still takes.
type Board struct {
	d BoardData
}

func NewBoard(d BoardData) *Board {
	return &Board{d: d}
}

// Show posts the status board of the channel of m in the thread of m. A board that cannot be read is told there.
func (b *Board) Show(ctx context.Context, m controllerslack.Message, product config.Project) error {
	board, err := b.read(ctx, m.ChannelID, product)
	if err != nil {
		if postErr := b.d.Slack.Thread(ctx, m.ChannelID, m.TS, fmt.Sprintf("Could not read the status: %s", err)); postErr != nil {
			log.Warn().Ctx(ctx).Err(postErr).Msgf("cannot tell the failed status board in thread %s", m.TS)
		}
		return fmt.Errorf("cannot read the status board of #%s: %w", product.SlackChannel, err)
	}
	if err := b.d.Slack.Board(ctx, m.ChannelID, m.TS, board); err != nil {
		return err
	}
	log.Info().Ctx(ctx).Msgf("posted the status board of #%s: %d PRs, %d in progress", product.SlackChannel, len(board.PRs), len(board.Work))
	return nil
}

func (b *Board) read(ctx context.Context, channelID string, product config.Project) (slackpost.Board, error) {
	runs, err := b.d.Runs.ListActive(ctx)
	if err != nil {
		return slackpost.Board{}, fmt.Errorf("cannot list the active runs: %w", err)
	}
	// a status asked in another channel shows the runs of the project, which all live in its Slack channel
	runs = slices.DeleteFunc(runs, func(r domain.Run) bool {
		if domain.ChannelID(channelID).Kind() == domain.ChannelSlack {
			return r.ChannelID != channelID
		}
		return r.Product != product.SlackChannel
	})
	board := slackpost.Board{Channel: product.SlackChannel}
	if board.Test, err = b.runningTest(runs, product); err != nil {
		return slackpost.Board{}, err
	}
	moves, err := b.d.Runs.PhaseMoves(ctx, product.SlackChannel)
	if err != nil {
		return slackpost.Board{}, err
	}
	times := newForecast(moves, b.d.Now())
	lefts := map[domain.IssueKey]time.Duration{}
	for _, run := range runs {
		left := times.remaining(run)
		lefts[run.IssueKey] = left
		repos, err := b.d.Runs.Repos(ctx, run.IssueKey)
		if err != nil {
			return slackpost.Board{}, fmt.Errorf("cannot read the repos of run %s: %w", run.IssueKey, err)
		}
		title, thread := b.title(ctx, run.IssueKey), b.threadURL(ctx, run)
		// a PR in rework is not ready to merge, unless the owner already asked to merge it and the run resolves a conflict
		open := slices.DeleteFunc(repos, func(r domain.RunRepo) bool {
			return r.PRURL == "" || (r.Watch.State != "" && r.Watch.State != prOpen) || (run.Phase != prPhase && !r.MergeWanted)
		})
		if len(open) == 0 {
			detail, err := b.workDetail(ctx, run, left)
			if err != nil {
				return slackpost.Board{}, err
			}
			board.Work = append(board.Work, slackpost.BoardWork{IssueKey: string(run.IssueKey), Title: title, ThreadURL: thread, Detail: detail})
			continue
		}
		for _, repo := range open {
			pr := slackpost.BoardPR{IssueKey: string(run.IssueKey), Title: title, PRURL: repo.PRURL, Repo: repo.Repo, ThreadURL: thread}
			pr.Left = fmt.Sprintf("about %s after the merge", roughly(left))
			if repo.MergeWanted || product.AutoMerge {
				pr.Left = fmt.Sprintf("about %s left", roughly(left))
			}
			if repo.MergeWanted {
				pr.State = prCardConflict
			}
			board.PRs = append(board.PRs, pr)
		}
	}
	waits, err := b.d.Waits.ListOpen(ctx)
	if err != nil {
		return slackpost.Board{}, err
	}
	for _, w := range waits {
		if w.ChannelID != channelID {
			continue
		}
		var blockers []string
		var before time.Duration
		for _, key := range w.After {
			blockers = append(blockers, string(key))
			before = max(before, lefts[key])
		}
		// the waits come oldest first, so a wait for a waiting issue finds its time here
		lefts[w.IssueKey] = before + times.whole()
		detail := fmt.Sprintf("waits for %s · about %s left", strings.Join(blockers, ", "), roughly(lefts[w.IssueKey]))
		board.Work = append(board.Work, slackpost.BoardWork{IssueKey: string(w.IssueKey), Title: b.title(ctx, w.IssueKey),
			ThreadURL: b.threadURL(ctx, domain.Run{IssueKey: w.IssueKey, ChannelID: w.ChannelID, ThreadTS: w.ThreadTS}), Detail: detail})
	}
	return board, nil
}

// runningTest is the test of the device when it belongs to the channel: the PR test of one of its runs, or the
// default branch test of one of its repos.
func (b *Board) runningTest(runs []domain.Run, product config.Project) (slackpost.BoardTest, error) {
	running, ok, err := b.d.Tests.Running()
	if err != nil {
		return slackpost.BoardTest{}, fmt.Errorf("cannot read the running test: %w", err)
	}
	if !ok {
		return slackpost.BoardTest{}, nil
	}
	slot := running.Slot
	if slot.IssueKey != "" && !slices.ContainsFunc(runs, func(r domain.Run) bool { return r.IssueKey == slot.IssueKey }) {
		return slackpost.BoardTest{}, nil
	}
	if _, ok := product.Repo(slot.Repo); slot.IssueKey == "" && !ok {
		return slackpost.BoardTest{}, nil
	}
	detail := fmt.Sprintf("running for %s", shortDuration(b.d.Now().Sub(slot.At)))
	if running.State.Phase == TestStarting {
		detail = fmt.Sprintf("starting: %s", running.State.Detail)
	}
	return slackpost.BoardTest{IssueKey: string(slot.IssueKey), ThreadTS: slot.ThreadTS, Repo: slot.Repo, Label: slot.Label(),
		Detail: detail, AppURL: running.State.URL}, nil
}

// workDetail says what a run without an open PR does now: its phase, what it waits for, and about how long it
// still takes.
func (b *Board) workDetail(ctx context.Context, run domain.Run, left time.Duration) (string, error) {
	parts := []string{string(run.Phase)}
	_, err := b.d.Asks.FindOpen(ctx, run.IssueKey)
	switch {
	case run.Phase == blockedPhase:
		parts = append(parts, "stuck: resume it from the control room")
	case err == nil:
		parts = append(parts, "waits for your answer in the thread")
	case !errors.Is(err, domain.ErrNotFound):
		return "", fmt.Errorf("cannot read the asks of run %s: %w", run.IssueKey, err)
	}
	if note := pauseNote(run.Pause); note != "" {
		parts = append(parts, note)
	}
	// a run that waits goes on for that long only after the wait
	if len(parts) > 1 {
		parts = append(parts, fmt.Sprintf("then about %s", roughly(left)))
	} else {
		parts = append(parts, fmt.Sprintf("about %s left", roughly(left)))
	}
	loops, err := b.d.Runs.Loops(ctx, run.IssueKey)
	if err != nil {
		return "", fmt.Errorf("cannot read the loops of run %s: %w", run.IssueKey, err)
	}
	for _, loop := range []domain.Loop{domain.LoopGate, domain.LoopReview, domain.LoopPR} {
		if n := loops[loop]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s loop %d", loop, n))
		}
	}
	if run.Priority == domain.PriorityUrgent || run.Priority == domain.PriorityHigh {
		parts = append(parts, fmt.Sprintf("%s priority", run.Priority))
	}
	return strings.Join(parts, " · "), nil
}

func pauseNote(p domain.Pause) string {
	switch p {
	case domain.PauseNone:
		return ""
	case domain.PauseStep, domain.PauseFrozen:
		return "paused: the device is short of memory or CPU"
	case domain.PauseLane, domain.PauseParked:
		return "waits for the QA lane"
	case domain.PauseTest:
		return "paused while your test runs"
	}
	return ""
}

// title is the title of the issue; the board shows the key alone when Linear does not answer.
func (b *Board) title(ctx context.Context, key domain.IssueKey) string {
	issue, err := b.d.Linear.IssueByKey(ctx, string(key))
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the title of %s for the status board", key)
		return ""
	}
	return issue.Title
}

// threadURL links the thread of a run; the board shows the key without a link when Slack does not answer.
func (b *Board) threadURL(ctx context.Context, run domain.Run) string {
	link, err := b.d.Slack.Permalink(ctx, run.ChannelID, run.ThreadTS)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot link the thread of %s for the status board", run.IssueKey)
		return ""
	}
	return link
}

func shortDuration(d time.Duration) string {
	minutes := int(d.Round(time.Minute).Minutes())
	if minutes < 60 {
		return fmt.Sprintf("%dm", minutes)
	}
	return fmt.Sprintf("%dh%02dm", minutes/60, minutes%60)
}

// MergeClick takes a click on the Merge button of a board row. The row shows the click at once; the merge then does
// what a click on the PR card does, and the PR card shows the result.
func (b *Board) MergeClick(ctx context.Context, c controllerslack.BoardMergeClick) error {
	b.closeRow(ctx, c.Row, boardMergeState)
	return b.d.Merger.Merge(ctx, controllerslack.MergeClick{IssueKey: c.IssueKey, PRURL: c.PRURL, ChannelID: c.Row.ChannelID})
}

// StopTestClick takes a click on the Stop test button of a board. The row loses its button when the test stopped or
// no longer runs; a test that still starts, or a stop that failed, is told in the thread of the board.
func (b *Board) StopTestClick(ctx context.Context, c controllerslack.BoardStopTestClick) error {
	stopped, err := b.stop(ctx, c)
	var line string
	switch {
	case errors.Is(err, ErrTestStarting):
		line = fmt.Sprintf("The test of %s is still starting. Stop it when it is up or has failed.", c.Repo)
	case err != nil:
		line = fmt.Sprintf("Could not stop the test of %s: %s", c.Repo, err)
	case stopped:
		b.closeRow(ctx, c.Row, fmt.Sprintf("Stopped the test of %s.", c.Repo))
		return nil
	default:
		b.closeRow(ctx, c.Row, fmt.Sprintf("The test of %s is stopped.", c.Repo))
		return nil
	}
	if err := b.d.Slack.Thread(ctx, c.Row.ChannelID, c.Row.ThreadTS, line); err != nil {
		return fmt.Errorf("cannot post to the thread of the status board: %w", err)
	}
	return nil
}

// stop stops the clicked test. A PR test counts only when its run lives in the channel of the board.
func (b *Board) stop(ctx context.Context, c controllerslack.BoardStopTestClick) (bool, error) {
	if c.IssueKey == "" {
		return b.d.Tests.StopMain(ctx, c.Row.ChannelID, c.ThreadTS, c.Repo)
	}
	run, err := b.d.Runs.FindByKey(ctx, domain.IssueKey(c.IssueKey))
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot find run %s: %w", c.IssueKey, err)
	}
	if run.ChannelID != c.Row.ChannelID {
		log.Info().Ctx(ctx).Msgf("ignored a test stop of run %s from the board in channel %s", run.IssueKey, c.Row.ChannelID)
		return false, nil
	}
	return b.d.Tests.Stop(ctx, run.IssueKey, c.Repo)
}

// closeRow puts state in place of the button of the clicked row. The board is only a view, so a failure is logged.
func (b *Board) closeRow(ctx context.Context, r slackpost.BoardRow, state string) {
	if err := b.d.Slack.CloseBoardRow(ctx, r, state); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot close row %s of the status board %s", r.BlockID, r.TS)
	}
}
