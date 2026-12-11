package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

type ITestMarkSlots interface {
	Current() (domain.TestSlot, bool, error)
}

type ITestMarkRuns interface {
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
}

type ITestMarkSlack interface {
	React(ctx context.Context, channelID, ts, name string) error
	Unreact(ctx context.Context, channelID, ts, name string) error
}

type TestMarksData struct {
	// Workspace is the agterm workspace of this service: only its own tests are marked.
	Workspace string
	Slots     ITestMarkSlots
	Runs      ITestMarkRuns
	Slack     ITestMarkSlack
	// File keeps the marked threads, so a restarted service removes the marks of a test that ended meanwhile.
	File  string
	Tick  time.Duration
	Sleep func(ctx context.Context, d time.Duration) error
}

// TestMarks shows in the channel which threads have an open test: it puts a reaction on the first message of each
// one and removes it when the test ends, whatever ended it.
type TestMarks struct {
	d TestMarksData
}

func NewTestMarks(d TestMarksData) *TestMarks {
	return &TestMarks{d: d}
}

// testThread is a thread by its first message.
type testThread struct {
	ChannelID string
	TS        string
}

// Run updates the marks every tick until the context ends; it returns the context's error then.
func (m *TestMarks) Run(ctx context.Context) error {
	for {
		if err := m.Update(ctx); err != nil && ctx.Err() == nil {
			log.Error().Ctx(ctx).Err(err).Msg("cannot update the test marks")
		}
		if err := m.d.Sleep(ctx, m.d.Tick); err != nil {
			return err
		}
	}
}

// Update makes the marks match the test that runs now. A mark that slack refuses is tried again at the next update.
func (m *TestMarks) Update(ctx context.Context) error {
	marked, err := m.load()
	if err != nil {
		return err
	}
	open, err := m.open(ctx)
	if err != nil {
		return err
	}
	var now []testThread
	for _, thread := range marked {
		if slices.Contains(open, thread) {
			now = append(now, thread)
			continue
		}
		if err := m.d.Slack.Unreact(ctx, thread.ChannelID, thread.TS, slackpost.ReactionTesting); err != nil && !gone(err) {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove the test mark of thread %s", thread.TS)
			now = append(now, thread)
		}
	}
	for _, thread := range open {
		if slices.Contains(now, thread) {
			continue
		}
		if err := m.d.Slack.React(ctx, thread.ChannelID, thread.TS, slackpost.ReactionTesting); err != nil && !gone(err) {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot mark thread %s as under test", thread.TS)
			continue
		}
		now = append(now, thread)
	}
	if slices.Equal(now, marked) {
		return nil
	}
	return m.save(now)
}

// gone reports whether the message of a mark is deleted, so there is nothing to mark.
func gone(err error) bool {
	return slackpost.ErrorCode(err) == "message_not_found"
}

// open lists the threads of the test that runs now.
func (m *TestMarks) open(ctx context.Context) ([]testThread, error) {
	slot, ok, err := m.d.Slots.Current()
	if err != nil {
		return nil, fmt.Errorf("cannot read the test slot: %w", err)
	}
	if !ok || slot.Workspace != m.d.Workspace {
		return nil, nil
	}
	if slot.IssueKey != "" {
		run, err := m.d.Runs.FindByKey(ctx, slot.IssueKey)
		if err != nil {
			return nil, fmt.Errorf("cannot find run %s: %w", slot.IssueKey, err)
		}
		return []testThread{{ChannelID: run.ChannelID, TS: run.ThreadTS}}, nil
	}
	var threads []testThread
	if slot.CardChannel != "" {
		threads = append(threads, testThread{ChannelID: slot.CardChannel, TS: slot.ThreadTS})
	}
	for _, ref := range slot.Repeats {
		thread := testThread{ChannelID: ref.ChannelID, TS: ref.ThreadTS}
		if !slices.Contains(threads, thread) {
			threads = append(threads, thread)
		}
	}
	return threads, nil
}

func (m *TestMarks) load() ([]testThread, error) {
	raw, err := os.ReadFile(m.d.File)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the test marks: %w", err)
	}
	var threads []testThread
	if err := json.Unmarshal(raw, &threads); err != nil {
		return nil, fmt.Errorf("cannot decode the test marks %s: %w", m.d.File, err)
	}
	return threads, nil
}

func (m *TestMarks) save(threads []testThread) error {
	raw, err := json.Marshal(threads)
	if err != nil {
		return fmt.Errorf("cannot encode the test marks: %w", err)
	}
	tmp := fmt.Sprintf("%s.tmp", m.d.File)
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("cannot write the test marks: %w", err)
	}
	if err := os.Rename(tmp, m.d.File); err != nil {
		return fmt.Errorf("cannot write the test marks: %w", err)
	}
	return nil
}
