package tests

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/cli"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/opencode"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/usecase"
)

type fakeSwitchSessions struct {
	mu       sync.Mutex
	nextID   int
	sessions map[string]fakeSession
	closed   []string
	renamed  []string
	created  []agterm.NewSessionData
}

type fakeSession struct {
	name    string
	harness string
	live    bool
	text    string
}

func newFakeSwitchSessions() *fakeSwitchSessions {
	return &fakeSwitchSessions{
		sessions: map[string]fakeSession{
			"ctl-1": {name: "auto main", harness: domain.HarnessAntigravity, live: true},
		},
	}
}

func (f *fakeSwitchSessions) NewSession(_ context.Context, d agterm.NewSessionData) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	id := "sess-" + string(rune('0'+f.nextID))
	h := domain.HarnessClaude
	if strings.Contains(d.Command, "opencode") {
		h = domain.HarnessOpenCode
	} else if strings.Contains(d.Command, "agy") {
		h = domain.HarnessAntigravity
	}
	f.sessions[id] = fakeSession{name: d.Name, harness: h, live: true}
	f.created = append(f.created, d)
	return id, nil
}

func (f *fakeSwitchSessions) SessionByName(_ context.Context, _, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, s := range f.sessions {
		if s.name == name && s.live {
			return id, nil
		}
	}
	return "", agterm.ErrNoSession
}

func (f *fakeSwitchSessions) Harness(_ context.Context, sessionID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[sessionID]
	if !ok || !s.live {
		return "", agterm.ErrNoSession
	}
	return s.harness, nil
}

func (f *fakeSwitchSessions) MoveToTop(context.Context, string) error        { return nil }
func (f *fakeSwitchSessions) SetContext(context.Context, string, string) error { return nil }
func (f *fakeSwitchSessions) Realized(_ context.Context, sessionID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[sessionID]
	if !ok || !s.live {
		return false, agterm.ErrNoSession
	}
	return true, nil
}
func (f *fakeSwitchSessions) Text(_ context.Context, sessionID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[sessionID].text, nil
}
func (f *fakeSwitchSessions) Type(context.Context, string, string) error { return nil }
func (f *fakeSwitchSessions) Close(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[sessionID]; ok {
		s.live = false
		f.sessions[sessionID] = s
	}
	f.closed = append(f.closed, sessionID)
	return nil
}
func (f *fakeSwitchSessions) Rename(_ context.Context, sessionID, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[sessionID]; ok {
		s.name = name
		f.sessions[sessionID] = s
	}
	f.renamed = append(f.renamed, sessionID+"="+name)
	return nil
}

type fakeRunInbox struct{}

func (fakeRunInbox) Put(domain.Run, string) error { return nil }

type fakeRunningSteps struct {
	keys []domain.IssueKey
}

func (f *fakeRunningSteps) Running() []domain.IssueKey { return f.keys }

type fakeQuotaControl struct{}

func (fakeQuotaControl) Send(context.Context, string, string) error { return nil }

func setupSwitchEnv(t *testing.T) (*repository.Run, *usecase.RunStarter, *usecase.HarnessSwitcher, *fakeSwitchSessions, *fakeRunningSteps, string) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	db, err := repository.Open(ctx, filepath.Join(root, "autopilot.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	runs := repository.NewRun(db)
	settingsDir := filepath.Join(root, ".workspace", "autopilot")
	require.NoError(t, os.MkdirAll(settingsDir, 0o755))

	fl := NewFakeLinear(t)
	fl.On("IssueByKey", func(map[string]any) LinearReply {
		return LinearReply{Data: map[string]any{"issue": map[string]any{
			"id": "i1", "identifier": "ACM-9", "title": "Switch test", "description": "", "branchName": "acm-9-switch", "url": "https://linear.app/acme/issue/ACM-9",
			"createdAt": "2026-12-28T06:00:00Z", "state": map[string]any{"name": "In Progress"},
		}}}
	})
	fs := NewFakeSlack(t)
	sessions := newFakeSwitchSessions()
	steps := &fakeRunningSteps{}
	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	product := config.Project{SlackChannel: "widgets", LinearTeam: "ACM", LinearProject: "widgets"}
	reg := config.Registry{AgtermWorkspace: "acme", Projects: []config.Project{product}}

	starter := usecase.NewRunStarter(usecase.RunStarterData{
		WorkspaceFolder:  root,
		Registry:         reg,
		AgtermWorkspace:  "acme",
		OwnerID:          "U1",
		Linear:           linear.NewClient(fl.URL(), "k", nil),
		Slack:            slackpost.NewPoster(fs.API()),
		Runs:             runs,
		Requests:         repository.NewIntakeRequest(db),
		Worktrees:        git.New(),
		Sessions:         sessions,
		Inbox:            fakeRunInbox{},
		Now:              func() time.Time { return now },
		Background:       ctx,
		PollInterval:     time.Millisecond,
		RealizedAttempts: 2,
		DialogAttempts:   1,
		ClaudeProjects:   filepath.Join(root, "claude-projects"),
		NewID:            func() string { return "claude-sess-1" },
		OpenCodeSession:  func(context.Context, string) (string, error) { return "", nil },
		SignedIn:         func(context.Context, string) error { return nil },
		AntigravityBrain: filepath.Join(root, "agy-brain"),
		EnsureAgy:        func() (string, error) { return ensureAgy, nil },
	})
	t.Cleanup(starter.Wait)

	switcher := usecase.NewHarnessSwitcher(usecase.HarnessSwitcherData{
		Starter:         starter,
		SettingsDir:     settingsDir,
		WorkspaceFolder: root,
		AgtermWorkspace: "acme",
		Runs:            runs,
		Steps:           steps,
		Sessions:        sessions,
		SignedIn:        func(context.Context, string) error { return nil },
		EnsureAgy:       func() (string, error) { return ensureAgy, nil },
		Now:             func() time.Time { return now },
	})
	_, err = runs.Create(ctx, domain.Run{
		IssueKey: "ACM-9", Product: "widgets", ChannelID: "C1", RequestTS: "1.0", ThreadTS: "1.0", Phase: "implementing",
	}, now)
	require.NoError(t, err)
	require.NoError(t, starter.Start(ctx, domain.Run{
		IssueKey: "ACM-9", Product: "widgets", ChannelID: "C1", RequestTS: "1.0", ThreadTS: "1.0", Phase: "implementing",
	}, product))
	return runs, starter, switcher, sessions, steps, settingsDir
}

func TestSwitchHarness_CrossHarnessClearsStaleFieldsAndPreservesSegments(t *testing.T) {
	runs, starter, switcher, sessions, _, _ := setupSwitchEnv(t)
	ctx := t.Context()

	require.NoError(t, runs.SetAgentSession(ctx, "ACM-9", conversation1, time.Now()))
	require.NoError(t, runs.SetModel(ctx, "ACM-9", "gemini-4-neon-high", time.Now()))

	// Switch Antigravity -> OpenCode OpenAI: stale agy slug and agent_session must not leak.
	res, err := switcher.Switch(ctx, usecase.SwitchHarnessData{
		Key: "ACM-9", To: "opencode", Provider: opencode.ProviderOpenAI, Trigger: "boundary", Reason: "ui switch",
	})
	require.NoError(t, err)
	require.True(t, res.Switched)
	require.Equal(t, "switched antigravity -> opencode", res.Message)

	stored, err := runs.FindByKey(ctx, "ACM-9")
	require.NoError(t, err)
	require.Equal(t, domain.HarnessOpenCode, stored.Harness)
	require.Equal(t, opencode.ProviderOpenAI, stored.Provider)
	require.Empty(t, stored.AgentSession)
	require.NotEqual(t, "gemini-4-neon-high", stored.Model)

	// Switch OpenCode -> Claude Code: fresh Claude session created without reusing stale agent_session.
	res2, err := switcher.Switch(ctx, usecase.SwitchHarnessData{
		Key: "ACM-9", To: "claude", Trigger: "manual", Reason: "review",
	})
	require.NoError(t, err)
	require.True(t, res2.Switched)
	stored2, err := runs.FindByKey(ctx, "ACM-9")
	require.NoError(t, err)
	require.Equal(t, domain.HarnessClaude, stored2.Harness)
	require.Empty(t, stored2.Provider)
	require.Equal(t, "claude-sess-1", stored2.AgentSession)

	segs, err := runs.ListSegments(ctx, "ACM-9")
	require.NoError(t, err)
	require.Len(t, segs, 3)
	require.Equal(t, []string{domain.HarnessAntigravity, domain.HarnessOpenCode, domain.HarnessClaude}, []string{segs[0].Harness, segs[1].Harness, segs[2].Harness})
	require.False(t, segs[0].EndedAt.IsZero())
	require.False(t, segs[1].EndedAt.IsZero())
	require.True(t, segs[2].EndedAt.IsZero())

	// Stored Claude run stays open when ReviveStuck sees an Antigravity control room.
	sessions.mu.Lock()
	closedBefore := len(sessions.closed)
	sessions.mu.Unlock()
	starter.ReviveStuck(ctx, map[string]config.Project{"C1": {SlackChannel: "widgets"}})
	starter.Wait()
	sessions.mu.Lock()
	require.Equal(t, closedBefore, len(sessions.closed))
	sessions.mu.Unlock()
}

func TestSwitchHarness_RefusesDuringActiveStepOrLineageLock(t *testing.T) {
	runs, _, switcher, _, steps, _ := setupSwitchEnv(t)
	ctx := t.Context()

	steps.keys = []domain.IssueKey{"ACM-9"}
	_, err := switcher.Switch(ctx, usecase.SwitchHarnessData{Key: "ACM-9", To: "claude"})
	require.ErrorContains(t, err, "red proof or gate is running")
	steps.keys = nil

	// Verify run-worktree CLI guard refuses auto-main switches inside .autopilot-runs.
	var out, errBuf bytes.Buffer
	code := cli.Run([]string{"switch-harness", "auto-main", "--to", "claude"}, cli.Env{
		Getenv: func(string) string { return "" },
		Getwd:  func() (string, error) { return "/ws/.autopilot-runs/ACM-9/repo", nil },
	}, &out, &errBuf)
	require.Equal(t, cli.ExitError, code)
	require.Contains(t, errBuf.String(), "refused in a run worktree")
	_ = runs
}

func TestSwitchHarness_ControlRoomSwitchesWithoutClosingRuns(t *testing.T) {
	runs, _, switcher, sessions, _, settingsDir := setupSwitchEnv(t)
	ctx := t.Context()

	runBefore, err := runs.FindByKey(ctx, "ACM-9")
	require.NoError(t, err)

	res, err := switcher.Switch(ctx, usecase.SwitchHarnessData{
		Key: domain.ControlRoomKey, To: "opencode", Provider: opencode.ProviderOpenAI, Trigger: "quota", Reason: "agy exhausted",
	})
	require.NoError(t, err)
	require.True(t, res.Switched)
	require.Equal(t, "switched antigravity -> opencode", res.Message)

	rawHarness, err := os.ReadFile(filepath.Join(settingsDir, "harness"))
	require.NoError(t, err)
	require.Equal(t, "opencode", strings.TrimSpace(string(rawHarness)))

	// Run session ACM-9 stayed live while old auto main (ctl-1) closed.
	live, err := sessions.Realized(ctx, runBefore.SessionID)
	require.NoError(t, err)
	require.True(t, live)

	segs, err := runs.ListSegments(ctx, domain.ControlRoomKey)
	require.NoError(t, err)
	require.Len(t, segs, 1)
	require.Equal(t, domain.HarnessOpenCode, segs[0].Harness)
	require.Equal(t, "quota", segs[0].Trigger)
}

func TestQuotaWatch_TriggersAutoSwitchOnQuotaExhaustion(t *testing.T) {
	now := time.Now().UTC()
	sessions := &quotaSessions{
		control: "ctl-1",
		harness: map[string]string{
			"ctl-1":  domain.HarnessAntigravity,
			"sess-9": domain.HarnessAntigravity,
		},
		screens: map[string]string{
			"ctl-1":  agyQuotaScreen("API Error: 429 RESOURCE_EXHAUSTED", "", quotaFooter),
			"sess-9": agyQuotaScreen("API Error: 429 RESOURCE_EXHAUSTED", "", quotaFooter),
		},
	}
	var marked []string
	var switched []domain.IssueKey
	watch := usecase.NewQuotaWatch(usecase.QuotaWatchData{
		AgtermWorkspace: "acme",
		Runs: &quotaRuns{runs: []domain.Run{
			{IssueKey: "ACM-9", SessionID: "sess-9", Harness: domain.HarnessAntigravity, Phase: "implementing"},
		}},
		Sessions: sessions,
		Control:  fakeQuotaControl{},
		MarkExhausted: func(_ context.Context, lane string, _ time.Time) error {
			marked = append(marked, lane)
			return nil
		},
		AutoSwitch: func(_ context.Context, key domain.IssueKey, _ string) (bool, error) {
			switched = append(switched, key)
			return true, nil
		},
		Now: func() time.Time { return now },
	})

	require.NoError(t, watch.Tick(t.Context()))
	require.Contains(t, marked, "antigravity/google")
	require.ElementsMatch(t, []domain.IssueKey{domain.ControlRoomKey, "ACM-9"}, switched)
}
