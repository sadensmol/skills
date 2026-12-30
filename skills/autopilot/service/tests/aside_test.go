package tests

import (
	"strings"
	"time"

	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

func (s *ResourceTestSuite) asidePosts() []string {
	var lines []string
	for _, p := range s.slack.Posts() {
		if strings.Contains(p.Text, "set aside") || strings.Contains(p.Text, "back in the queue") {
			lines = append(lines, p.Text)
		}
	}
	return lines
}

func (s *ResourceTestSuite) TestAnAsideReleasesTheProjectBarrierAndTheRunComesBackAtItsTime() {
	// a higher-priority run that cannot finish must not hold the device: set aside, lower work goes on
	s.projects.set(widgetsRepo, domain.MemoryQA, lightQA)
	s.setProduct(newRunKey, "gadgets")
	s.Require().Equal(socket.CodeOK, s.enterQA(newRunKey).Code)
	s.Require().Equal(socket.CodePaused, s.enterQA(oldRunKey).Code, "the barrier holds before the aside")

	s.Require().NoError(s.watch.SetAside(s.Ctx, newRunKey, s.Clock.Now().Add(8*time.Hour), "the gate fails on a flaky host"))

	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.Equal(domain.PauseAside, run.Pause)
	s.Equal("the gate fails on a flaky host", run.Aside.Reason)
	s.Contains(s.closer.closed, "sess-"+string(newRunKey))
	s.Contains(s.device.killed, 301)
	s.tick(calmDevice)
	s.Equal(socket.CodeOK, s.enterQA(oldRunKey).Code, "the aside releases the barrier")
	s.Equal(domain.PauseAside, s.pauses()[newRunKey], "the lane never wakes a run set aside")

	s.Clock.Advance(8 * time.Hour)
	s.tick(calmDevice)

	run, err = s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.False(run.Aside.Set())
	s.Equal(domain.PauseNone, run.Pause)
	s.Contains(s.waker.lines, string(newRunKey)+": autopilot resumed "+string(newRunKey)+": continue the run")
	posts := s.asidePosts()
	s.Require().Len(posts, 2)
	s.Contains(posts[0], "is set aside: the gate fails on a flaky host. Other work goes first. It is tried again at")
	s.Contains(posts[1], "is back in the queue: its aside time ended")
}

func (s *ResourceTestSuite) TestAnAsideNeverStopsARunningGateAndKeepsItsBounds() {
	gate := s.runningGate(oldRunKey)
	err := s.watch.SetAside(s.Ctx, oldRunKey, time.Time{}, "needs a product decision")
	s.ErrorIs(err, usecase.ErrAsideStep)
	s.steps.Stop(oldRunKey)
	<-gate

	s.Error(s.watch.SetAside(s.Ctx, midRunKey, s.Clock.Now().Add(10*time.Minute), "too short"))
	s.Error(s.watch.SetAside(s.Ctx, midRunKey, s.Clock.Now().Add(72*time.Hour), "too long"))
	run, err := s.runs.FindByKey(s.Ctx, midRunKey)
	s.Require().NoError(err)
	s.False(run.Aside.Set())
}

func (s *ResourceTestSuite) TestAnOwnerAsideRequiresAnOpenAsk() {
	s.Require().Equal(socket.CodeOK, s.enterQA(newRunKey).Code)

	handler := socket.NewAsideHandler(s.watch, s.Clock.Now)
	reply := handler(s.Ctx, socket.Request{Key: string(newRunKey), Text: "repair the test fixtures after merging main"})

	s.Equal(socket.CodeError, reply.Code)
	s.Contains(reply.Error, "open owner question")
	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.False(run.Aside.Set())
	s.Equal(domain.PauseNone, run.Pause)
	s.Empty(s.closer.closed)
	s.Empty(s.device.killed)
	s.Empty(s.asidePosts())
}

func (s *ResourceTestSuite) TestAnOwnerAsideWithoutAnOpenAskReturnsToTheQueue() {
	now := s.Clock.Now()
	s.Require().NoError(s.runs.SetAside(s.Ctx, newRunKey, domain.Aside{At: now, Reason: "repair the test fixtures"}, now))
	s.Require().NoError(s.runs.SetPause(s.Ctx, newRunKey, domain.PauseAside, nil, now))

	s.tick(calmDevice)

	run, err := s.runs.FindByKey(s.Ctx, newRunKey)
	s.Require().NoError(err)
	s.False(run.Aside.Set())
	s.Equal(domain.PauseNone, run.Pause)
	s.Contains(s.waker.lines, string(newRunKey)+": autopilot resumed "+string(newRunKey)+": continue the run")
}

func (s *ResourceTestSuite) TestTheOwnersReplyEndsAnAsideThatWaitsForThem() {
	s.guard.UseAsides(s.watch)
	// sess-1 is the live session of the fake agterm tree: the owner's line reaches it
	s.Require().NoError(s.runs.SetSession(s.Ctx, oldRunKey, "sess-1", s.T().TempDir(), s.Clock.Now()))
	_, err := s.guard.Open(s.Ctx, oldRunKey, "Which layout should this use?", []domain.AskOption{
		{ID: "old", Label: "Use the old layout"},
		{ID: "new", Label: "Use the new layout"},
	})
	s.Require().NoError(err)
	s.Require().NoError(s.watch.SetAside(s.Ctx, oldRunKey, time.Time{}, "needs a product decision"))
	s.Contains(s.asidePosts()[0], "It waits for your reply in this thread.")
	s.Clock.Advance(72 * time.Hour)
	s.tick(calmDevice)
	run, err := s.runs.FindByKey(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.True(run.Aside.ForOwner(), "an owner aside has no end time")

	s.Require().NoError(s.guard.ThreadReply(s.Ctx, controllerslack.Message{
		ChannelID: statusChannelID, UserID: statusOwnerID, Text: "use the old layout", TS: "1700009000.000100", ThreadTS: "1.0",
	}))

	run, err = s.runs.FindByKey(s.Ctx, oldRunKey)
	s.Require().NoError(err)
	s.False(run.Aside.Set())
	s.Equal(domain.PauseNone, run.Pause)
	s.Contains(s.asidePosts()[1], "is back in the queue: you replied")
	s.Empty(s.waker.lines, "the owner's own line wakes the session, not a resume line")
}
