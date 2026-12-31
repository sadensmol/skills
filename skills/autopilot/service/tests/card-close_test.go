package tests

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const (
	cardCloseChannel = "C0CARD"
	cardCloseOther   = "C0OTHER"
	cardCloseThread  = "1700000100.000001"
	cardCloseTS      = "1700000100.000002"
	cardCloseTS2     = "1700000100.000003"
	cardCloseState   = "Approved."
	cardCloseRunKey  = domain.IssueKey("ACM-31")
	cardCloseRunEnd  = "Run ended."
)

var cardClosePauses = []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
	16 * time.Minute, 32 * time.Minute, time.Hour}

type cardCloseControl struct {
	mu    sync.Mutex
	lines []string
	err   error
}

func (c *cardCloseControl) Send(_ context.Context, _, line string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	c.lines = append(c.lines, line)
	return nil
}

func (c *cardCloseControl) Lines() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func (c *cardCloseControl) Refuse(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

type CardCloseTestSuite struct {
	Suite
	slack   *FakeSlack
	control *cardCloseControl
	closes  *usecase.CardCloses
	poster  *slackpost.Poster
	runs    *repository.Run
}

func TestCardCloseTestSuite(t *testing.T) {
	suite.Run(t, new(CardCloseTestSuite))
}

func (s *CardCloseTestSuite) SetupTest() {
	s.Suite.SetupTest()
	s.slack = NewFakeSlack(s.T())
	s.control = &cardCloseControl{}
	s.service()
}

func (s *CardCloseTestSuite) service() {
	s.closes = usecase.NewCardCloses(usecase.CardClosesData{
		Retries: repository.NewCardCloseRetry(s.DB), Control: s.control, Now: s.Clock.Now,
	})
	s.poster = slackpost.NewPoster(s.slack.API())
	s.poster.GateCardCloses(s.closes)
	s.runs = repository.NewRun(s.DB)
}

func (s *CardCloseTestSuite) restart() {
	s.Require().NoError(s.DB.Close())
	reopened, err := repository.Open(s.Ctx, s.DBPath)
	s.Require().NoError(err)
	s.DB = reopened
	s.service()
}

func (s *CardCloseTestSuite) breakCard(channel, ts string) {
	s.slack.AddReply(channel, cardCloseThread, ts, fmt.Sprintf(`{"type":"message","user":"UBOT","ts":%q,"text":"Review ready","blocks":[`+
		`{"type":"section","text":{"type":"mrkdwn","text":"Review ready"}},`+
		`{"type":"actions","elements":[{"type":"button","action_id":"approve","text":{"type":"plain_text","text":"Approve"}}]}]}`, ts))
}

func (s *CardCloseTestSuite) fixCard(channel, ts, state string) {
	s.slack.AddReply(channel, cardCloseThread, ts, fmt.Sprintf(`{"type":"message","user":"UBOT","ts":%q,"text":"Review ready","blocks":[`+
		`{"type":"section","text":{"type":"mrkdwn","text":"Review ready"}},`+
		`{"type":"context","block_id":"card-closed","elements":[{"type":"plain_text","text":%q}]}]}`, ts, state))
}

func (s *CardCloseTestSuite) closeCard(channel, ts, state string) error {
	return s.poster.CloseCard(s.Ctx, slackpost.CardLocation{ChannelID: channel, ThreadTS: cardCloseThread, TS: ts}, state)
}

func (s *CardCloseTestSuite) updatesOf(channel, ts string) int {
	n := 0
	for _, update := range s.slack.Updates() {
		if update.Channel == channel && update.TS == ts {
			n++
		}
	}
	return n
}

func (s *CardCloseTestSuite) giveUp(channel, ts, state string) {
	for i := range domain.CardCloseFailureCap {
		s.Require().Error(s.closeCard(channel, ts, state))
		if i < len(cardClosePauses) {
			s.Clock.Advance(cardClosePauses[i])
		}
	}
}

func (s *CardCloseTestSuite) endedRun() {
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: cardCloseRunKey, ChannelID: cardCloseChannel, ThreadTS: cardCloseThread,
		RequestTS: cardCloseThread, CardTS: cardCloseTS, Phase: "done"}, s.Clock.Now())
	s.Require().NoError(err)
	s.Require().NoError(s.runs.End(s.Ctx, cardCloseRunKey, s.Clock.Now()))
}

func (s *CardCloseTestSuite) reconciliation() *usecase.CardReconciliation {
	return usecase.NewCardReconciliation(usecase.CardReconciliationData{
		Runs: s.runs, Slack: s.poster, Guard: usecase.NewAsk(usecase.AskData{}), Now: s.Clock.Now, Closes: s.closes,
	})
}

func (s *CardCloseTestSuite) brokenRetries() *repository.CardCloseRetry {
	db, err := repository.Open(s.Ctx, filepath.Join(s.T().TempDir(), "broken.db"))
	s.Require().NoError(err)
	s.Require().NoError(db.Close())
	return repository.NewCardCloseRetry(db)
}

func (s *CardCloseTestSuite) TestHoldsAFailedCardUntilItsOneMinutePauseEnds() {
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.breakCard(cardCloseChannel, cardCloseTS2)

	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.Clock.Advance(59 * time.Second)
	held := s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState)
	s.Require().ErrorIs(held, usecase.ErrCardCloseHeld)
	s.Equal(1, s.updatesOf(cardCloseChannel, cardCloseTS))
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS2, cardCloseState))
	s.Equal(1, s.updatesOf(cardCloseChannel, cardCloseTS2))
	s.Clock.Advance(time.Second)
	again := s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState)

	s.Require().Error(again)
	s.NotErrorIs(again, usecase.ErrCardCloseHeld)
	s.Equal(2, s.updatesOf(cardCloseChannel, cardCloseTS))
}

func (s *CardCloseTestSuite) TestPauseDoublesAfterEachFailureUpToAnHour() {
	s.breakCard(cardCloseChannel, cardCloseTS)

	for i, pause := range cardClosePauses {
		s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
		s.Clock.Advance(pause - time.Second)
		s.Require().ErrorIs(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState), usecase.ErrCardCloseHeld, "failure %d", i+1)
		s.Require().Equal(i+1, s.updatesOf(cardCloseChannel, cardCloseTS), "failure %d", i+1)
		s.Clock.Advance(time.Second)
	}
}

func (s *CardCloseTestSuite) TestHeldCloseReportsHeldAndNeverClosed() {
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.fixCard(cardCloseChannel, cardCloseTS, cardCloseState)
	s.Clock.Advance(30 * time.Second)

	err := s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState)

	s.Require().ErrorIs(err, usecase.ErrCardCloseHeld)
	s.Equal(1, s.updatesOf(cardCloseChannel, cardCloseTS))
}

func (s *CardCloseTestSuite) TestPauseHoldsAfterARestart() {
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))

	s.restart()
	s.Clock.Advance(30 * time.Second)
	err := s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState)

	s.Require().ErrorIs(err, usecase.ErrCardCloseHeld)
	s.Equal(1, s.updatesOf(cardCloseChannel, cardCloseTS))
}

func (s *CardCloseTestSuite) TestFailureCountSurvivesARestart() {
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.Clock.Advance(time.Minute)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))

	s.restart()
	s.Clock.Advance(90 * time.Second)
	s.Require().ErrorIs(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState), usecase.ErrCardCloseHeld)
	s.Clock.Advance(30 * time.Second)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.Clock.Advance(4*time.Minute - time.Second)
	held := s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState)

	s.Require().ErrorIs(held, usecase.ErrCardCloseHeld)
	s.Equal(3, s.updatesOf(cardCloseChannel, cardCloseTS))
}

func (s *CardCloseTestSuite) TestGivesUpAfterTheEighthFailureWithOneFault() {
	s.breakCard(cardCloseChannel, cardCloseTS)
	for _, pause := range cardClosePauses {
		s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
		s.Clock.Advance(pause)
	}
	s.Require().Empty(s.control.Lines())

	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.Require().Len(s.control.Lines(), 1)
	for range 3 {
		s.Clock.Advance(10 * time.Hour)
		s.Require().ErrorIs(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState), usecase.ErrCardCloseHeld)
	}

	s.Equal(domain.CardCloseFailureCap, s.updatesOf(cardCloseChannel, cardCloseTS))
	lines := s.control.Lines()
	s.Require().Len(lines, 1)
	s.Contains(lines[0], cardCloseTS)
	s.Contains(lines[0], cardCloseChannel)
	s.Contains(lines[0], cardCloseThread)
	s.Contains(lines[0], "cards-reconcile")
}

func (s *CardCloseTestSuite) TestFaultThatTheControlRoomRefusesIsRetriedHourlyAndSentOnce() {
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.control.Refuse(fmt.Errorf("no control room session"))
	s.giveUp(cardCloseChannel, cardCloseTS, cardCloseState)
	s.control.Refuse(nil)

	s.Clock.Advance(59 * time.Minute)
	s.Require().ErrorIs(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState), usecase.ErrCardCloseHeld)
	s.Require().Empty(s.control.Lines())
	s.Clock.Advance(time.Minute)
	s.Require().ErrorIs(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState), usecase.ErrCardCloseHeld)
	s.Clock.Advance(2 * time.Hour)
	s.Require().ErrorIs(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState), usecase.ErrCardCloseHeld)

	s.Len(s.control.Lines(), 1)
	s.Equal(domain.CardCloseFailureCap, s.updatesOf(cardCloseChannel, cardCloseTS))
}

func (s *CardCloseTestSuite) TestRepeatedClosesOfAHeldCardMakeOneSlackWrite() {
	s.breakCard(cardCloseChannel, cardCloseTS)

	for range 30 {
		err := s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState)
		s.Require().Error(err)
		s.Clock.Advance(time.Second)
	}

	s.Equal(1, s.updatesOf(cardCloseChannel, cardCloseTS))
}

func (s *CardCloseTestSuite) TestAutomaticRepairLeavesAGivenUpRunCardAloneAndQuiet() {
	s.endedRun()
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.giveUp(cardCloseChannel, cardCloseTS, cardCloseRunEnd)
	s.fixCard(cardCloseChannel, cardCloseTS, cardCloseRunEnd)
	cards := s.reconciliation()

	for range 3 {
		s.Clock.Advance(5 * time.Minute)
		s.Require().NoError(cards.Tick(s.Ctx))
	}

	s.Equal(domain.CardCloseFailureCap, s.updatesOf(cardCloseChannel, cardCloseTS))
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{cardCloseRunKey}, keys)
	s.Require().ErrorIs(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseRunEnd), usecase.ErrCardCloseHeld)
}

func (s *CardCloseTestSuite) TestSuccessfulCloseClearsTheRecordAndTheNextFailurePausesOneMinute() {
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.Clock.Advance(time.Minute)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.Clock.Advance(2 * time.Minute)
	s.fixCard(cardCloseChannel, cardCloseTS, cardCloseState)
	s.Require().NoError(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.breakCard(cardCloseChannel, cardCloseTS)

	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.Clock.Advance(59 * time.Second)
	s.Require().ErrorIs(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState), usecase.ErrCardCloseHeld)
	s.Clock.Advance(time.Second)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))

	s.Equal(5, s.updatesOf(cardCloseChannel, cardCloseTS))
}

func (s *CardCloseTestSuite) TestCardsReconcileReleasesAGivenUpRunCardAndClosesIt() {
	s.endedRun()
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.giveUp(cardCloseChannel, cardCloseTS, cardCloseRunEnd)
	s.fixCard(cardCloseChannel, cardCloseTS, cardCloseRunEnd)
	handler := socket.NewCardReconciliationHandler(s.reconciliation())

	response := handler(s.Ctx, socket.Request{Verb: socket.VerbCardsReconcile, Key: string(cardCloseRunKey)})

	s.Require().Equal(socket.CodeOK, response.Code, response.Error)
	s.Contains(response.Output, fmt.Sprintf("released 1 held card(s) in channel %s; reconciled %s: 1 cards", cardCloseChannel, cardCloseRunKey))
	s.Equal(domain.CardCloseFailureCap+1, s.updatesOf(cardCloseChannel, cardCloseTS))
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Empty(keys)
}

func (s *CardCloseTestSuite) TestCardsReconcileReleasesOnlyTheCardsOfTheRunChannel() {
	s.endedRun()
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.breakCard(cardCloseOther, cardCloseTS2)
	s.Require().Error(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseRunEnd))
	s.Require().Error(s.closeCard(cardCloseOther, cardCloseTS2, cardCloseState))
	s.fixCard(cardCloseChannel, cardCloseTS, cardCloseRunEnd)
	s.fixCard(cardCloseOther, cardCloseTS2, cardCloseState)
	s.Clock.Advance(10 * time.Second)
	handler := socket.NewCardReconciliationHandler(s.reconciliation())

	response := handler(s.Ctx, socket.Request{Verb: socket.VerbCardsReconcile, Key: string(cardCloseRunKey)})

	s.Require().Equal(socket.CodeOK, response.Code, response.Error)
	s.Contains(response.Output, fmt.Sprintf("released 1 held card(s) in channel %s;", cardCloseChannel))
	s.Equal(2, s.updatesOf(cardCloseChannel, cardCloseTS))
	s.Require().ErrorIs(s.closeCard(cardCloseOther, cardCloseTS2, cardCloseState), usecase.ErrCardCloseHeld)
	s.Equal(1, s.updatesOf(cardCloseOther, cardCloseTS2))
}

func (s *CardCloseTestSuite) TestCloseThatRunsOutOfItsDeadlinePausesTheCard() {
	card := slackpost.CardLocation{ChannelID: cardCloseChannel, ThreadTS: cardCloseThread, TS: cardCloseTS}
	ctx, cancel := context.WithTimeout(s.Ctx, 50*time.Millisecond)
	defer cancel()
	hung := s.closes.Close(ctx, card, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	s.Require().ErrorIs(hung, context.DeadlineExceeded)
	s.Clock.Advance(30 * time.Second)
	calls := 0

	// a hung Slack close whose deadline ended must still pause the card, else every loop retries it with no pause
	held := s.closes.Close(s.Ctx, card, func(context.Context) error {
		calls++
		return nil
	})

	s.Require().ErrorIs(held, usecase.ErrCardCloseHeld)
	s.Zero(calls)
}

func (s *CardCloseTestSuite) TestCanceledCloseIsNotCountedAsAFailure() {
	card := slackpost.CardLocation{ChannelID: cardCloseChannel, ThreadTS: cardCloseThread, TS: cardCloseTS}
	ctx, cancel := context.WithCancel(s.Ctx)
	stopped := s.closes.Close(ctx, card, func(context.Context) error {
		cancel()
		return context.Canceled
	})
	s.Require().ErrorIs(stopped, context.Canceled)
	calls := 0

	err := s.closes.Close(s.Ctx, card, func(context.Context) error {
		calls++
		return nil
	})

	s.Require().NoError(err)
	s.Equal(1, calls)
}

func (s *CardCloseTestSuite) TestSecondCloseOfACardInFlightIsHeldWithoutCallingSlack() {
	card := slackpost.CardLocation{ChannelID: cardCloseChannel, ThreadTS: cardCloseThread, TS: cardCloseTS}
	started := make(chan struct{})
	release := make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- s.closes.Close(s.Ctx, card, func(context.Context) error {
			close(started)
			<-release
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		s.FailNow("the first close never started")
	}
	calls := 0

	second := s.closes.Close(s.Ctx, card, func(context.Context) error {
		calls++
		return nil
	})

	close(release)
	s.Require().NoError(<-first)
	s.Require().ErrorIs(second, usecase.ErrCardCloseHeld)
	s.Zero(calls)
}

func (s *CardCloseTestSuite) TestCloseIsRefusedWhenItsRetryRecordCannotBeRead() {
	closes := usecase.NewCardCloses(usecase.CardClosesData{Retries: s.brokenRetries(), Control: s.control, Now: s.Clock.Now})
	card := slackpost.CardLocation{ChannelID: cardCloseChannel, ThreadTS: cardCloseThread, TS: cardCloseTS}
	calls := 0

	err := closes.Close(s.Ctx, card, func(context.Context) error {
		calls++
		return nil
	})

	s.Require().Error(err)
	s.Zero(calls)
}

func (s *CardCloseTestSuite) TestCardsReconcileReleasesTheHeldCardsOfAnActiveRun() {
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: cardCloseRunKey, ChannelID: cardCloseChannel, ThreadTS: cardCloseThread,
		RequestTS: cardCloseThread, CardTS: cardCloseTS, Phase: "implement"}, s.Clock.Now())
	s.Require().NoError(err)
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.giveUp(cardCloseChannel, cardCloseTS, cardCloseState)
	s.fixCard(cardCloseChannel, cardCloseTS, cardCloseState)
	handler := socket.NewCardReconciliationHandler(s.reconciliation())

	response := handler(s.Ctx, socket.Request{Verb: socket.VerbCardsReconcile, Key: string(cardCloseRunKey)})

	s.Require().Equal(socket.CodeError, response.Code)
	s.Contains(response.Error, fmt.Sprintf("released 1 held card(s) in channel %s;", cardCloseChannel))
	s.Require().NoError(s.closeCard(cardCloseChannel, cardCloseTS, cardCloseState))
	s.Equal(domain.CardCloseFailureCap+1, s.updatesOf(cardCloseChannel, cardCloseTS))
}

func (s *CardCloseTestSuite) TestCardsReconcileThatCannotReleaseHeldCardsLeavesTheRunPending() {
	s.endedRun()
	s.fixCard(cardCloseChannel, cardCloseTS, cardCloseRunEnd)
	cards := usecase.NewCardReconciliation(usecase.CardReconciliationData{
		Runs: s.runs, Slack: s.poster, Guard: usecase.NewAsk(usecase.AskData{}), Now: s.Clock.Now,
		Closes: usecase.NewCardCloses(usecase.CardClosesData{Retries: s.brokenRetries(), Control: s.control, Now: s.Clock.Now}),
	})
	handler := socket.NewCardReconciliationHandler(cards)

	response := handler(s.Ctx, socket.Request{Verb: socket.VerbCardsReconcile, Key: string(cardCloseRunKey)})

	s.Require().Equal(socket.CodeError, response.Code)
	s.Zero(s.updatesOf(cardCloseChannel, cardCloseTS))
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{cardCloseRunKey}, keys)
}

func (s *CardCloseTestSuite) TestReviewCardBesideAGivenUpCardIsClosedOnceOverManyTicks() {
	// a confirmed review card was rewritten on every 2 s review tick while another card of the review was given up
	const reviewState = "Approved on the review page"
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: cardCloseRunKey, ChannelID: cardCloseChannel, ThreadTS: cardCloseThread,
		RequestTS: cardCloseThread, Phase: "implement"}, s.Clock.Now())
	s.Require().NoError(err)
	s.breakCard(cardCloseChannel, cardCloseTS2)
	s.giveUp(cardCloseChannel, cardCloseTS2, reviewState)
	s.fixCard(cardCloseChannel, cardCloseTS, reviewState)
	dir := s.T().TempDir()
	store := repository.NewDocumentReview(dir)
	record := domain.DocumentReview{ID: "review-two-cards", IssueKey: cardCloseRunKey, Repo: "acme-app", Local: true,
		Dir: filepath.Join(dir, "review-two-cards"), Decision: "approved", Delivered: true, StatusReported: true,
		Messages: []string{cardCloseTS, cardCloseTS2}}
	s.Require().NoError(store.Save(record, true))
	reviews := usecase.NewDocumentReviews(usecase.DocumentReviewsData{Dir: dir, Runs: s.runs, Slack: s.poster, Background: s.Ctx})
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reviews.Run(ctx)
	}()

	s.Require().Eventually(func() bool { return s.updatesOf(cardCloseChannel, cardCloseTS) >= 1 }, 10*time.Second, 20*time.Millisecond)
	time.Sleep(4500 * time.Millisecond)
	cancel()
	<-done

	s.Equal(1, s.updatesOf(cardCloseChannel, cardCloseTS))
	s.Equal(domain.CardCloseFailureCap, s.updatesOf(cardCloseChannel, cardCloseTS2))
	stored, err := store.Find(record.ID)
	s.Require().NoError(err)
	s.False(stored.ButtonsClosed)
}

func (s *CardCloseTestSuite) TestEndedRunPRCardBesideAGivenUpRunCardIsClosedOnceOverManyTicks() {
	// a confirmed PR card was rewritten on every PR watch tick while the run card was given up
	const prState = "Run ended. PR remains open."
	s.endedRun()
	s.Require().NoError(s.runs.SetPR(s.Ctx, cardCloseRunKey, "acme-app", "https://github.com/acme/app/pull/7", s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRCard(s.Ctx, cardCloseRunKey, "acme-app", domain.PRCard{TS: cardCloseTS2, Text: "PR ready"}, s.Clock.Now()))
	s.breakCard(cardCloseChannel, cardCloseTS)
	s.giveUp(cardCloseChannel, cardCloseTS, cardCloseRunEnd)
	s.fixCard(cardCloseChannel, cardCloseTS2, prState)
	cards := usecase.NewCardReconciliation(usecase.CardReconciliationData{
		Runs: s.runs, Slack: s.poster, GH: &documentReviewGit{}, Guard: usecase.NewAsk(usecase.AskData{}), Now: s.Clock.Now, Closes: s.closes,
	})

	for range 5 {
		s.Clock.Advance(5 * time.Minute)
		s.Require().NoError(cards.Tick(s.Ctx))
	}

	s.Equal(1, s.updatesOf(cardCloseChannel, cardCloseTS2))
	s.Equal(domain.CardCloseFailureCap, s.updatesOf(cardCloseChannel, cardCloseTS))
	keys, err := s.runs.EndedWithUnreconciledCards(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]domain.IssueKey{cardCloseRunKey}, keys)
}

func (s *CardCloseTestSuite) TestCloseThatSucceedsAsItsCallerStopsClearsTheRecord() {
	// a success whose caller context ended at once kept the stale record, so the next failure continued the old count
	card := slackpost.CardLocation{ChannelID: cardCloseChannel, ThreadTS: cardCloseThread, TS: cardCloseTS}
	refused := func(context.Context) error { return errors.New("slack refused the update") }
	s.Require().Error(s.closes.Close(s.Ctx, card, refused))
	s.Clock.Advance(time.Minute)
	ctx, cancel := context.WithCancel(s.Ctx)
	s.Require().NoError(s.closes.Close(ctx, card, func(context.Context) error {
		cancel()
		return nil
	}))
	s.Require().Error(s.closes.Close(s.Ctx, card, refused))
	s.Clock.Advance(time.Minute)
	calls := 0

	err := s.closes.Close(s.Ctx, card, func(context.Context) error {
		calls++
		return nil
	})

	s.Require().NoError(err)
	s.Equal(1, calls)
}
