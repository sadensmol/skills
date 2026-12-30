package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/antigravity"
	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/opencode"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/transcript"
)

// ICheckLinear runs the Linear start checks.
type ICheckLinear interface {
	CheckStart(ctx context.Context, check linear.StartCheck) error
}

// IChannels lists the Slack channels the bot can see.
type IChannels interface {
	Channels(ctx context.Context) ([]slackpost.Channel, error)
}

// LinearStartCheck is the Linear part of the start checks: the organisation, and in linear.team (when set) and in
// the team of every project the statuses and the default label, then the Linear project of every project that
// names one.
func LinearStartCheck(registry config.Registry) linear.StartCheck {
	check := linear.StartCheck{
		Workspace:    registry.Linear.Workspace,
		Statuses:     registry.Linear.Statuses,
		DefaultLabel: registry.Linear.DefaultLabel,
	}
	if registry.Linear.Team != "" {
		check.TeamKeys = append(check.TeamKeys, registry.Linear.Team)
	}
	for _, p := range registry.Projects {
		check.TeamKeys = append(check.TeamKeys, p.LinearTeam)
		if p.LinearProject != "" {
			check.Projects = append(check.Projects, linear.ProjectRef{TeamKey: p.LinearTeam, Name: p.LinearProject})
		}
	}
	return check
}

// StartChecks runs the start checks of the service and returns the served projects by Slack channel id.
// It fails with the name that does not match: the Linear organisation, a status, a team, a project or a channel.
func StartChecks(ctx context.Context, lin ICheckLinear, slack IChannels, registry config.Registry) (map[string]config.Project, error) {
	if err := lin.CheckStart(ctx, LinearStartCheck(registry)); err != nil {
		return nil, fmt.Errorf("linear start check: %w", err)
	}
	channels, err := projectChannels(ctx, slack, registry.Projects)
	if err != nil {
		return nil, fmt.Errorf("slack start check: %w", err)
	}
	served := make(map[string]config.Project, len(registry.Projects))
	for n, p := range registry.Projects {
		if err := channels[n].Err; err != nil {
			return nil, fmt.Errorf("slack start check: %w: create the channel or invite the bot to it", err)
		}
		served[channels[n].ID] = p
	}
	return served, nil
}

// the harnesses that a session can run
const (
	harnessClaude      = domain.HarnessClaude
	harnessOpenCode    = domain.HarnessOpenCode
	harnessAntigravity = domain.HarnessAntigravity
)

const (
	runFolder       = "run"
	// checkpointFolder, in the run folder, holds the checkpoint file of each mission: its finished sub-steps.
	checkpointFolder = "checkpoints"
	issueFile       = "issue.md"
	// inboxFile holds the lines that wait for the run session's inbox waiter.
	inboxFile = "inbox.md"
	maxSessionTitle = 50
	// controlSession is the name of the control room session; run sessions sit right after it, at the top.
	controlSession = "auto main"
	stuckNote      = "%s is stuck: %s. Fix it, then reply `retry` in this thread; a restart of the service retries it too."
	// restartLine tells a resumed or still living run session to go on from its run log.
	restartLine = "autopilot restarted %s: continue the run"
)

// IStartLinear is the part of the Linear client that the run start uses.
type IStartLinear interface {
	IssueByKey(ctx context.Context, key string) (linear.Issue, error)
	LinkedProjects(ctx context.Context, description string) ([]linear.LinkedProject, error)
	Comment(ctx context.Context, issueID, body string) error
	IsAsset(link string) bool
	Download(ctx context.Context, link string) ([]byte, error)
}

// IStartWaits lists the open waits of issues on other issues.
type IStartWaits interface {
	ListOpen(ctx context.Context) ([]domain.Wait, error)
}

// IStartSlack is the part of the Slack poster that the run start uses.
type IStartSlack interface {
	IReactSlack
	Thread(ctx context.Context, channelID, threadTS, text string) error
	Mention(ctx context.Context, channelID, threadTS, userID, text string) error
}

// IStartRuns is the part of the run store that the run start uses.
type IStartRuns interface {
	SetSession(ctx context.Context, key domain.IssueKey, sessionID, worktreeBase string, now time.Time) error
	SetAgentSession(ctx context.Context, key domain.IssueKey, agentSession string, now time.Time) error
	SetHarness(ctx context.Context, key domain.IssueKey, harness string, now time.Time) error
	SetProvider(ctx context.Context, key domain.IssueKey, provider string, now time.Time) error
	SetModel(ctx context.Context, key domain.IssueKey, model string, now time.Time) error
	SetIssueCreatedAt(ctx context.Context, key domain.IssueKey, createdAt, now time.Time) error
	ListActive(ctx context.Context) ([]domain.Run, error)
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
}

type IHarnessSegments interface {
	StartSegment(ctx context.Context, seg domain.HarnessSegment) (domain.HarnessSegment, error)
	CloseSegment(ctx context.Context, key domain.IssueKey, endedAt time.Time) error
	ListSegments(ctx context.Context, key domain.IssueKey) ([]domain.HarnessSegment, error)
	SwitchRunHarness(ctx context.Context, key domain.IssueKey, harness, provider, model string, now time.Time) error
	HasLineageLock(ctx context.Context, key domain.IssueKey) (string, error)
}

type HarnessEvalRequest struct {
	Caller           string
	Scope            string
	WorkspaceBase    string
	RunID            string
	Phase            string
	TaskDomain       string
	TaskSummary      string
	Capability       string
	Complexity       string
	Risk             string
	BaselineHarness  string
	BaselineProvider string
	CurrentHarness   string
	CurrentProvider  string
	ContextTokens    int
	LineageLocked    bool
}

type HarnessEvalResult struct {
	DecisionID        string
	Mode              string
	SelectedHarness   string
	SelectedProvider  string
	EffectiveHarness  string
	EffectiveProvider string
	EffectiveModel    string
	SwitchRecommended bool
	Reason            string
}

// IStartRequests is the part of the intake record that the run start uses.
type IStartRequests interface {
	Claim(ctx context.Context, channelID, requestTS string, now time.Time) (domain.IntakeRequest, error)
}

// IWorktrees makes and removes the git worktrees of a run.
type IWorktrees interface {
	AddWorktree(ctx context.Context, d git.AddWorktreeData) (git.Added, error)
	RemoveWorktree(ctx context.Context, repo, dir, branch string, deleteBranch bool) error
}

// IRunLines puts a line into the inbox of a run session.
type IRunLines interface {
	Put(run domain.Run, line string) error
}

// ISessions drives the agterm sessions.
type ISessions interface {
	NewSession(ctx context.Context, d agterm.NewSessionData) (string, error)
	SessionByName(ctx context.Context, workspace, name string) (string, error)
	Harness(ctx context.Context, sessionID string) (string, error)
	MoveToTop(ctx context.Context, sessionID string) error
	SetContext(ctx context.Context, sessionID, text string) error
	Realized(ctx context.Context, sessionID string) (bool, error)
	Text(ctx context.Context, sessionID string) (string, error)
	Type(ctx context.Context, sessionID, text string) error
	Close(ctx context.Context, sessionID string) error
}

type RunStarterData struct {
	FixtureBranch func(context.Context, domain.IssueKey, string) (string, error)
	WorkspaceFolder string
	Registry        config.Registry
	Projects        IControlProjects
	RepoPath        func(repo string) string
	AgtermWorkspace string
	// OwnerID is the Slack user id that a stuck run asks for help.
	OwnerID         string
	Linear          IStartLinear
	Slack           IStartSlack
	Runs            IStartRuns
	Requests        IStartRequests
	Worktrees       IWorktrees
	Sessions        ISessions
	// Inbox holds the lines for the run sessions: the service never types a line into a run session.
	Inbox IRunLines
	// Blockers reads the blocked-by relations of issues in Linear; nil reads none. With Waits it tells a run in a
	// dependency wait, which a restart does not wake: its line comes when the blocker is done.
	Blockers func(context.Context, []string) (map[string][]linear.IssueRef, error)
	// Waits lists the open waits of issues on other issues; nil lists none.
	Waits IStartWaits
	Now   func() time.Time
	// Background is the service context: the watch of a started session stops when it ends.
	Background context.Context
	// PollInterval is the pause between two polls of a session.
	PollInterval time.Duration
	// RealizedAttempts bounds the wait for a session to get a terminal.
	RealizedAttempts int
	// DialogAttempts bounds the watch for the start dialogs after the session is realized.
	DialogAttempts int
	// ClaudeProjects is the folder of the Claude Code transcripts; a run session resumes only a session found there.
	ClaudeProjects string
	// NewID makes the id of a new Claude Code session.
	NewID func() string
	// OpenCodeSession finds the newest OpenCode session of a folder, which a new run session resumes; empty when none.
	OpenCodeSession func(ctx context.Context, dir string) (string, error)
	// ControlProvider is the OpenCode provider of the control room, which a run takes at its first OpenCode start;
	// empty when the control room has none. Nil is empty.
	ControlProvider func() (string, error)
	// ControlModel is the OpenCode model (provider/model#variant) of the control room, which a new run takes at its
	// first OpenCode start when present. Nil is empty.
	ControlModel func() (string, error)
	// SignedIn fails when OpenCode on this machine has no sign-in for a provider; nil is opencode.SignedIn.
	SignedIn func(ctx context.Context, provider string) error
	// Providers reads the per-role model table; nil is opencode.LoadProviders.
	Providers func() (opencode.Providers, error)
	// AntigravityBrain is the folder of the agy conversations; a run session resumes only a conversation found there.
	AntigravityBrain string
	// EnsureAgy finds the script that installs, updates and checks agy; nil is antigravity.EnsureScript.
	EnsureAgy func() (string, error)
	// Segments tracks harness switch segments; if nil, RunStarter checks whether Runs implements IHarnessSegments.
	Segments IHarnessSegments
	// EvaluateHarness picks a harness and model for new runs; nil keeps auto main's harness.
	EvaluateHarness func(ctx context.Context, req HarnessEvalRequest) (HarnessEvalResult, error)
}

// RunStarter makes a run's worktrees and starts its session.
type RunStarter struct {
	d  RunStarterData
	wg sync.WaitGroup
	// mu lets one start, revive or delivery run at a time, so a dead session is replaced once.
	mu sync.Mutex
}

func NewRunStarter(d RunStarterData) *RunStarter {
	if d.Projects == nil { d.Projects = config.NewProjectStore(d.Registry) }
	if d.ControlProvider == nil {
		d.ControlProvider = func() (string, error) { return "", nil }
	}
	if d.SignedIn == nil {
		d.SignedIn = opencode.SignedIn
	}
	if d.Providers == nil {
		d.Providers = opencode.LoadProviders
	}
	if d.EnsureAgy == nil {
		d.EnsureAgy = antigravity.EnsureScript
	}
	if d.Segments == nil {
		if segs, ok := d.Runs.(IHarnessSegments); ok {
			d.Segments = segs
		}
	}
	return &RunStarter{d: d}
}

// Wait blocks until every background watch has ended; the service calls it after its context ends.
func (s *RunStarter) Wait() {
	s.wg.Wait()
}

type madeWorktree struct {
	repo, dir, branch string
	createdBranch     bool
}

// watch is what the background goroutine of a started session needs.
type watch struct {
	run       domain.Run
	sessionID string
	harness   string
}

// startState is what a start made so far; a failure undoes it.
type startState struct {
	worktrees []madeWorktree
	sessionID string
	// resume continues the old OpenCode conversation of the run; a first start never does.
	resume bool
}

// Start makes one worktree per repo on the issue's branch, then the run session, and announces the run to the other
// active runs. On a failure it undoes what it made and asks the owner for help; the run stays active, so a retry reply
// or a restart starts it again.
func (s *RunStarter) Start(ctx context.Context, run domain.Run, product config.Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var made startState
	err := s.launch(ctx, run, product, &made)
	if err == nil {
		s.announce(ctx, run.IssueKey)
		return nil
	}
	if errors.Is(err, ErrLaneBusy) { return err }
	s.undo(ctx, made)
	s.stuck(ctx, run, err.Error())
	return err
}

func (s *RunStarter) launch(ctx context.Context, run domain.Run, product config.Project, made *startState) error {
	if err := s.projectWait(ctx, run); err != nil { return err }
	issue, err := s.d.Linear.IssueByKey(ctx, string(run.IssueKey))
	if err != nil {
		return fmt.Errorf("cannot read issue %s: %w", run.IssueKey, err)
	}
	if run.IssueCreatedAt.IsZero() {
		if issue.Key != string(run.IssueKey) || issue.CreatedAt.IsZero() {
			log.Warn().Ctx(ctx).Msgf("tracker creation date of issue %s is missing or mismatched; remains unknown for refresh", run.IssueKey)
		} else {
			if err := s.d.Runs.SetIssueCreatedAt(ctx, run.IssueKey, issue.CreatedAt, s.d.Now()); err != nil {
				return fmt.Errorf("cannot store tracker creation date of run %s: %w", run.IssueKey, err)
			}
			run.IssueCreatedAt = issue.CreatedAt
		}
	}
	if issue.Branch == "" {
		return fmt.Errorf("issue %s has no branch name", run.IssueKey)
	}
	base := filepath.Join(s.d.WorkspaceFolder, domain.RunsFolder, string(run.IssueKey))
	for _, repo := range product.Repos {
		w := madeWorktree{repo: s.d.RepoPath(repo.Name), dir: filepath.Join(base, repo.Name), branch: issue.Branch}
		if s.d.FixtureBranch != nil {
			branch, err := s.d.FixtureBranch(ctx, run.IssueKey, repo.Name)
			if err != nil { return fmt.Errorf("cannot restore fixture generation branch: %w", err) }
			if branch != "" { w.branch = branch }
		}
		added, err := s.d.Worktrees.AddWorktree(ctx, git.AddWorktreeData{
			Repo: w.repo, Dir: w.dir, Branch: w.branch, DefaultBranch: repo.DefaultBranch,
		})
		if err != nil {
			return fmt.Errorf("cannot make the worktree of %s: %w", repo.Name, err)
		}
		if added.Worktree {
			w.createdBranch = added.Branch
			made.worktrees = append(made.worktrees, w)
		}
	}
	if err := os.MkdirAll(filepath.Join(base, runFolder), 0o755); err != nil {
		return fmt.Errorf("cannot make the run folder: %w", err)
	}
	attachments := s.downloadAttachments(ctx, filepath.Join(base, runFolder, attachmentsFolder), issue.Description)
	projects, err := s.d.Linear.LinkedProjects(ctx, issue.Description)
	if err != nil {
		return fmt.Errorf("cannot read the linked project of issue %s: %w", run.IssueKey, err)
	}
	if err := writeIssueFile(filepath.Join(base, runFolder, issueFile), issue, attachments, projects); err != nil {
		return fmt.Errorf("cannot write %s: %w", issueFile, err)
	}
	control, err := s.d.Sessions.SessionByName(ctx, s.d.AgtermWorkspace, controlSession)
	if err != nil {
		return fmt.Errorf("cannot find the control room session: %w", err)
	}
	if err := s.d.Sessions.MoveToTop(ctx, control); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot move session %s to the top of workspace %s", control, s.d.AgtermWorkspace)
	}
	var harness, decisionID string
	if run.Harness != "" {
		harness = run.Harness
	} else {
		roomHarness, err := s.d.Sessions.Harness(ctx, control)
		if err != nil {
			return fmt.Errorf("cannot select the run harness: %w", err)
		}
		harness = roomHarness
		if s.d.EvaluateHarness != nil {
			evalRes, evalErr := s.d.EvaluateHarness(ctx, HarnessEvalRequest{
				Caller:          "autopilot.start",
				Scope:           "run",
				WorkspaceBase:   s.d.WorkspaceFolder,
				RunID:           string(run.IssueKey),
				Phase:           string(run.Phase),
				TaskSummary:     issue.Title,
				Capability:      "code",
				Complexity:      "medium",
				Risk:            "medium",
				BaselineHarness: roomHarness,
			})
			if evalErr != nil {
				log.Warn().Ctx(ctx).Err(evalErr).Msgf("harness evaluation failed for %s: falling back to %s", run.IssueKey, roomHarness)
			} else {
				decisionID = evalRes.DecisionID
				if chosen := normalizeServiceHarness(evalRes.EffectiveHarness); chosen != "" {
					harness = chosen
				}
				if evalRes.Mode == "enforce" && harness == harnessOpenCode && evalRes.EffectiveProvider != "" && run.Provider == "" {
					run.Provider = evalRes.EffectiveProvider
					if err := s.d.Runs.SetProvider(ctx, run.IssueKey, run.Provider, s.d.Now()); err != nil {
						return fmt.Errorf("cannot store evaluated provider of run %s: %w", run.IssueKey, err)
					}
				}
				if evalRes.Mode == "enforce" && evalRes.EffectiveModel != "" && run.Model == "" {
					run.Model = evalRes.EffectiveModel
					if err := s.d.Runs.SetModel(ctx, run.IssueKey, run.Model, s.d.Now()); err != nil {
						return fmt.Errorf("cannot store evaluated model of run %s: %w", run.IssueKey, err)
					}
				}
			}
		}
	}
	var agentSession, command, resumed string
	if harness == harnessOpenCode && made.resume {
		if resumed, err = s.d.OpenCodeSession(ctx, base); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot find the OpenCode session of run %s: it starts with a new one", run.IssueKey)
		}
	}
	if harness == harnessOpenCode {
		if err := s.recordProvider(ctx, &run, resumed != ""); err != nil {
			return err
		}
	}
	var profile opencode.Profile
	if harness == harnessOpenCode {
		if profile, err = s.openCodeProfile(ctx, run); err != nil {
			return err
		}
	}
	switch {
	case resumed != "":
		command = opencode.ResumeLine(profile, resumed)
	case harness == harnessOpenCode:
		command = opencode.StartLine(profile, fmt.Sprintf("/autopilot run %s", run.IssueKey))
	case harness == harnessAntigravity:
		if agentSession, command, err = s.antigravityLine(ctx, run, base); err != nil {
			return err
		}
	case run.NativeHarness() == harnessClaude && s.hasTranscript(ctx, run.AgentSession):
		agentSession = run.AgentSession
		command = fmt.Sprintf("claude --dangerously-skip-permissions --resume %s '%s'", agentSession, fmt.Sprintf(restartLine, run.IssueKey))
	default:
		agentSession = s.d.NewID()
		command = fmt.Sprintf("claude --dangerously-skip-permissions --session-id %s '/autopilot run %s'", agentSession, run.IssueKey)
	}
	made.sessionID, err = s.d.Sessions.NewSession(ctx, agterm.NewSessionData{
		After:   control,
		Cwd:     base,
		Name:    fmt.Sprintf("auto %s · %s", run.IssueKey, shortTitle(issue.Title)),
		Command: command,
	})
	if err != nil {
		return fmt.Errorf("cannot create the run session: %w", err)
	}
	if err := s.d.Runs.SetSession(ctx, run.IssueKey, made.sessionID, base, s.d.Now()); err != nil {
		return fmt.Errorf("cannot store the run session: %w", err)
	}
	if err := s.d.Runs.SetAgentSession(ctx, run.IssueKey, agentSession, s.d.Now()); err != nil {
		return fmt.Errorf("cannot store the agent session of the run: %w", err)
	}
	if err := s.d.Runs.SetHarness(ctx, run.IssueKey, harness, s.d.Now()); err != nil {
		return fmt.Errorf("cannot store the harness of the run: %w", err)
	}
	if s.d.Segments != nil {
		if existing, segErr := s.d.Segments.ListSegments(ctx, run.IssueKey); segErr == nil && len(existing) == 0 {
			if _, segErr := s.d.Segments.StartSegment(ctx, domain.HarnessSegment{
				IssueKey:     run.IssueKey,
				Harness:      harness,
				Provider:     run.Provider,
				Model:        run.Model,
				AgentSession: agentSession,
				Phase:        string(run.Phase),
				Trigger:      "start",
				DecisionID:   decisionID,
				StartedAt:    s.d.Now(),
			}); segErr != nil {
				log.Warn().Ctx(ctx).Err(segErr).Msgf("cannot record initial harness segment for %s", run.IssueKey)
			}
		}
	}
	if err := s.d.Sessions.SetContext(ctx, made.sessionID, issue.URL); err != nil {
		return fmt.Errorf("cannot set the session context: %w", err)
	}
	if resumed != "" {
		// a resumed OpenCode session gets no prompt at its start, so the restart line goes through the inbox
		run.WorktreeBase = base
		if err := s.d.Inbox.Put(run, fmt.Sprintf(restartLine, run.IssueKey)); err != nil {
			return err
		}
	}
	s.wg.Add(1)
	run.WorktreeBase = base
	go s.watchSession(watch{run: run, sessionID: made.sessionID, harness: harness})
	return nil
}

// recordProvider records the OpenCode provider and model of the run. A run takes the provider of the control room at
// its first OpenCode start and keeps it: a resume or a revive never switches it. A run that has an OpenCode
// conversation from before the provider record ran on the owner's config, openai, and keeps it, also in a later fresh
// session.
func (s *RunStarter) recordProvider(ctx context.Context, run *domain.Run, resumes bool) error {
	if run.Provider == "" {
		provider := opencode.ProviderOpenAI
		if !resumes {
			var err error
			if provider, err = s.d.ControlProvider(); err != nil {
				return fmt.Errorf("cannot read the OpenCode provider of the control room: %w", err)
			}
			if provider == "" {
				provider = opencode.ProviderOpenAI
			}
		}
		providers, err := s.providers(provider)
		if err != nil {
			return err
		}
		if err := providers.Check(provider); err != nil {
			return err
		}
		if err := s.d.Runs.SetProvider(ctx, run.IssueKey, provider, s.d.Now()); err != nil {
			return fmt.Errorf("cannot store the OpenCode provider of run %s: %w", run.IssueKey, err)
		}
		run.Provider = provider
	}
	if run.Model == "" && !resumes && s.d.ControlModel != nil {
		model, err := s.d.ControlModel()
		if err != nil {
			return fmt.Errorf("cannot read the OpenCode model of the control room: %w", err)
		}
		if model != "" && strings.HasPrefix(model, fmt.Sprintf("%s/", run.Provider)) {
			if err := s.d.Runs.SetModel(ctx, run.IssueKey, model, s.d.Now()); err != nil {
				return fmt.Errorf("cannot store the OpenCode model of run %s: %w", run.IssueKey, err)
			}
			run.Model = model
		}
	}
	return nil
}

// openCodeProfile is the profile of the run's OpenCode session, on the provider and model that recordProvider kept.
func (s *RunStarter) openCodeProfile(ctx context.Context, run domain.Run) (opencode.Profile, error) {
	providers, err := s.providers(run.Provider)
	if err != nil {
		return opencode.Profile{}, err
	}
	profile, err := providers.Profile(run.Provider)
	if err != nil {
		return opencode.Profile{}, err
	}
	if run.Model != "" && strings.HasPrefix(run.Model, fmt.Sprintf("%s/", run.Provider)) {
		profile.Model = run.Model
	}
	if profile.Provider != "" {
		if err := s.d.SignedIn(ctx, profile.Provider); err != nil {
			return opencode.Profile{}, err
		}
	}
	return profile, nil
}

// antigravityLine is the agy line of the run session and the conversation it resumes. agy cannot take a conversation
// id up front: a new conversation is stored once the hook wrote it to the session file. A run resumes its conversation
// when agy still has it. The run folder is trusted for the session, so agy asks nothing at its start.
func (s *RunStarter) antigravityLine(ctx context.Context, run domain.Run, base string) (string, string, error) {
	ensure, err := s.d.EnsureAgy()
	if err != nil {
		return "", "", fmt.Errorf("cannot find the agy setup script: %w", err)
	}
	file := domain.AntigravitySessionPath(base)
	conversation := ""
	if run.NativeHarness() == harnessAntigravity {
		conversation = run.AgentSession
	}
	if conversation == "" {
		if conversation, err = transcript.ReadAntigravitySessionFile(file); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot read the agy conversation of run %s: it starts with a new one", run.IssueKey)
		}
	}
	if conversation != "" && !s.hasAntigravityTranscript(ctx, conversation) {
		conversation = ""
	}
	// the hook of the new session writes the file again: an old id there would be taken for the new conversation
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("cannot clear the agy session file of run %s: %w", run.IssueKey, err)
	}
	line := antigravity.LineData{
		Ensure: ensure, SessionFile: file, Model: antigravity.Model(run.Model), Conversation: conversation, Trusted: antigravity.Trusted(base),
	}
	line.Prompt = fmt.Sprintf("/autopilot run %s", run.IssueKey)
	if conversation != "" {
		line.Prompt = fmt.Sprintf(restartLine, run.IssueKey)
	}
	command, err := antigravity.Line(line)
	if err != nil {
		return "", "", err
	}
	return conversation, command, nil
}

// hasAntigravityTranscript reports whether agy stored the conversation, so that it can be resumed.
func (s *RunStarter) hasAntigravityTranscript(ctx context.Context, conversation string) bool {
	found, err := transcript.HasAntigravityConversation(s.d.AntigravityBrain, conversation)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot look for the agy conversation %s", conversation)
		return false
	}
	return found
}

// providers is the per-role model table for a run on provider. OpenAI and a run from before the provider record
// need none, so they never depend on it.
func (s *RunStarter) providers(provider string) (opencode.Providers, error) {
	if provider == "" || provider == opencode.ProviderOpenAI {
		return nil, nil
	}
	providers, err := s.d.Providers()
	if err != nil {
		return nil, fmt.Errorf("cannot read the per-role models of %s: %w", provider, err)
	}
	return providers, nil
}

// hasTranscript reports whether Claude Code stored the transcript of the session, so that it can be resumed.
func (s *RunStarter) hasTranscript(ctx context.Context, agentSession string) bool {
	if agentSession == "" {
		return false
	}
	found, err := filepath.Glob(filepath.Join(s.d.ClaudeProjects, "*", fmt.Sprintf("%s.jsonl", agentSession)))
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot look for the transcript of agent session %s", agentSession)
		return false
	}
	return len(found) > 0
}

// wake puts the restart line into the inbox of a living run session that shows its prompt, so a session that ended its
// turn while the service was down goes on. An open dialog gets nothing: the session waits for a person there.
func (s *RunStarter) wake(ctx context.Context, run domain.Run) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.projectWait(ctx, run); err != nil {
		if errors.Is(err, ErrLaneBusy) { return false, nil }
		return false, err
	}
	harness, err := s.d.Sessions.Harness(ctx, run.SessionID)
	if err != nil {
		return false, fmt.Errorf("cannot detect the harness of run %s: %w", run.IssueKey, err)
	}
	if harness == harnessClaude || harness == harnessAntigravity {
		text, err := s.d.Sessions.Text(ctx, run.SessionID)
		if err != nil {
			return false, fmt.Errorf("cannot read session %s of run %s: %w", run.SessionID, run.IssueKey, err)
		}
		if !promptReady(harness, text) {
			return false, nil
		}
	}
	if err := s.d.Inbox.Put(run, fmt.Sprintf(restartLine, run.IssueKey)); err != nil {
		return false, err
	}
	return true, nil
}

// Revive starts the session of an active run again when the run has no live session: it died, or it never got a
// terminal. The worktrees and the phase stay; the new session resumes the old conversation of its harness when there
// is one, and continues from the run log. It is false, and does
// nothing, when the session lives. A failed start asks the owner for help again and keeps the run.
func (s *RunStarter) Revive(ctx context.Context, run domain.Run, product config.Project) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// the caller read the run before it got the lock: another caller may have started its session meanwhile
	current, err := s.d.Runs.FindByKey(ctx, run.IssueKey)
	if err != nil {
		return false, fmt.Errorf("cannot find run %s: %w", run.IssueKey, err)
	}
	return s.revive(ctx, current, product)
}

func (s *RunStarter) revive(ctx context.Context, run domain.Run, product config.Project) (bool, error) {
	if err := s.projectWait(ctx, run); err != nil {
		if errors.Is(err, ErrLaneBusy) { return false, nil }
		return false, err
	}
	if run.SessionID != "" {
		live, err := s.d.Sessions.Realized(ctx, run.SessionID)
		switch {
		case err == nil && live:
			return false, nil
		case err != nil && !errors.Is(err, agterm.ErrNoSession):
			return false, fmt.Errorf("cannot check the session of run %s: %w", run.IssueKey, err)
		}
		// agterm-server keeps an ended session as a row until it is closed
		if err := s.d.Sessions.Close(ctx, run.SessionID); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot close the stuck session %s of run %s", run.SessionID, run.IssueKey)
		}
	}
	log.Info().Ctx(ctx).Msgf("starting the run session of %s again", run.IssueKey)
	made := startState{resume: true}
	if err := s.launch(ctx, run, product, &made); err != nil {
		s.undo(ctx, made)
		s.stuck(ctx, run, err.Error())
		return true, fmt.Errorf("cannot start the session of run %s again: %w", run.IssueKey, err)
	}
	return true, nil
}

func (s *RunStarter) projectWait(ctx context.Context, run domain.Run) error {
	if run.Phase == "planning" || run.Phase == "todo" { return nil }
	active, err := s.d.Runs.ListActive(ctx)
	if err != nil { return fmt.Errorf("cannot check project completion before starting %s: %w", run.IssueKey, err) }
	if why := projectBarrier(active, s.d.Projects, run); why != "" { return fmt.Errorf("%w: %s", ErrLaneBusy, why) }
	return nil
}

// Deliver puts one line into the run's inbox, which the session's waiter takes. A session that is gone is started
// again, and the new session takes the line first.
func (s *RunStarter) Deliver(ctx context.Context, key domain.IssueKey, line string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if run.SessionID == "" {
		return fmt.Errorf("run %s has no session yet", key)
	}
	if err := s.d.Inbox.Put(run, line); err != nil {
		return err
	}
	_, err = s.d.Sessions.Realized(ctx, run.SessionID)
	if errors.Is(err, agterm.ErrNoSession) {
		product, err := runProject(s.d.Registry, run)
		if err != nil {
			return err
		}
		if _, err := s.revive(ctx, run, product); err != nil {
			return err
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot check session %s of run %s: %w", run.SessionID, key, err)
	}
	return nil
}

func appendLine(path, line string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, line)
	return err
}

// idlePhases are the phases in which a run only waits for a person: its session starts again when a line arrives.
var idlePhases = []domain.Phase{"pr", blockedPhase}

// ReviveStuck revives, in the background, every working run without a live session, and wakes every working run
// whose session lives; the service calls it at start. products maps a Slack channel id to its project.
func (s *RunStarter) ReviveStuck(ctx context.Context, products map[string]config.Project) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		runs, err := s.d.Runs.ListActive(ctx)
		if err != nil {
			log.Error().Ctx(ctx).Err(err).Msg("cannot list the runs to revive")
			return
		}
		slices.SortStableFunc(runs, runOrder(runs, s.d.Projects))
		s.closeForeign(ctx, runs)
		waiting := s.dependencyWaits(ctx, runs)
		for _, run := range runs {
			// a paused run gets its session and its resume line only when the pause ends: a line now would wake it into
			// the pause, and a new session would start a step the pause refuses
			if slices.Contains(idlePhases, run.Phase) || run.Pause != domain.PauseNone {
				continue
			}
			product, ok := products[run.ChannelID]
			if !ok {
				log.Warn().Ctx(ctx).Msgf("cannot revive run %s: channel %s is not served", run.IssueKey, run.ChannelID)
				continue
			}
			revived, err := s.Revive(ctx, run, product)
			if err != nil {
				log.Error().Ctx(ctx).Err(err).Msgf("cannot revive run %s", run.IssueKey)
				continue
			}
			if revived {
				log.Info().Ctx(ctx).Msgf("revived the run session of %s", run.IssueKey)
				continue
			}
			if why, ok := waiting[domain.IssueKey(strings.ToUpper(string(run.IssueKey)))]; ok {
				log.Info().Ctx(ctx).Msgf("did not wake run %s: it waits for %s", run.IssueKey, why)
				continue
			}
			woke, err := s.wake(ctx, run)
			switch {
			case err != nil:
				log.Error().Ctx(ctx).Err(err).Msgf("cannot wake run %s", run.IssueKey)
			case woke:
				log.Info().Ctx(ctx).Msgf("woke the run session of %s", run.IssueKey)
			default:
				log.Warn().Ctx(ctx).Msgf("did not wake run %s: session %s shows no prompt", run.IssueKey, run.SessionID)
			}
		}
	}()
}

// dependencyWaits names, for each working run in a dependency wait, what it waits for: an open issue wait or a
// blocked-by relation in Linear to an issue that is neither completed nor canceled. A read that fails names none, so
// the run is woken as before.
func (s *RunStarter) dependencyWaits(ctx context.Context, runs []domain.Run) map[domain.IssueKey]string {
	waiting := map[domain.IssueKey]string{}
	if s.d.Waits != nil {
		waits, err := s.d.Waits.ListOpen(ctx)
		if err != nil {
			log.Warn().Ctx(ctx).Err(err).Msg("cannot list the open waits before waking the runs")
		}
		for _, w := range waits {
			waiting[domain.IssueKey(strings.ToUpper(string(w.IssueKey)))] = "an open dependency wait"
		}
	}
	if s.d.Blockers == nil {
		return waiting
	}
	keys := make([]string, 0, len(runs))
	for _, run := range runs {
		if !slices.Contains(idlePhases, run.Phase) && run.Pause == domain.PauseNone {
			keys = append(keys, string(run.IssueKey))
		}
	}
	if len(keys) == 0 {
		return waiting
	}
	refs, err := s.d.Blockers(ctx, keys)
	if err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot read the Linear blockers before waking the runs")
		return waiting
	}
	for _, key := range keys {
		var open []string
		for _, ref := range refs[key] {
			if ref.Open() {
				open = append(open, ref.Key)
			}
		}
		if len(open) > 0 {
			waiting[domain.IssueKey(strings.ToUpper(key))] = "its open blocker " + strings.Join(open, ", ")
		}
	}
	return waiting
}

// closeForeign closes a run session only when its live harness differs from that run's stored harness (falling back to
// auto main only for legacy runs with no stored harness). Runs keep their own harness across restarts.
func (s *RunStarter) closeForeign(ctx context.Context, runs []domain.Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := ""
	if control, err := s.d.Sessions.SessionByName(ctx, s.d.AgtermWorkspace, controlSession); err == nil {
		if detected, err := s.d.Sessions.Harness(ctx, control); err == nil {
			room = detected
		}
	}
	for _, run := range runs {
		if run.SessionID == "" {
			continue
		}
		want := run.Harness
		if want == "" {
			want = room
		}
		if want == "" {
			continue
		}
		have, err := s.d.Sessions.Harness(ctx, run.SessionID)
		if err != nil || have == want {
			continue
		}
		if err := s.d.Sessions.Close(ctx, run.SessionID); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot close the %s session of run %s", have, run.IssueKey)
			continue
		}
		log.Info().Ctx(ctx).Msgf("closed the %s session of run %s: it belongs in %s", have, run.IssueKey, want)
	}
}

// watchSession waits for the session to get a terminal, then answers the start dialogs.
// It runs after Start returned, so a sleeping Mac never blocks intake.
func (s *RunStarter) watchSession(w watch) {
	defer s.wg.Done()
	ctx := s.d.Background
	realized, err := s.waitRealized(ctx, w)
	if err == nil && realized && w.harness == harnessClaude {
		err = s.answerDialog(ctx, w.sessionID, harnessClaude)
	}
	if err == nil && realized && w.harness == harnessAntigravity {
		err = s.captureConversation(ctx, w)
	}
	if (err == nil && realized) || ctx.Err() != nil {
		return
	}
	if run, findErr := s.d.Runs.FindByKey(ctx, w.run.IssueKey); findErr == nil && !run.EndedAt.IsZero() {
		// a canceled run closes its session, which is no fault
		return
	}
	if err == nil {
		s.stuck(ctx, w.run, "the run session never got a terminal")
		return
	}
	if errors.Is(err, agterm.ErrNoSession) {
		s.stuck(ctx, w.run, "the run session exited before it started work")
		return
	}
	log.Error().Ctx(ctx).Err(err).Msgf("cannot watch the run session of %s", w.run.IssueKey)
}

// waitRealized polls until the session has a terminal; it logs the wait once when it has not.
func (s *RunStarter) waitRealized(ctx context.Context, w watch) (bool, error) {
	noted := false
	for range s.d.RealizedAttempts {
		ok, err := s.d.Sessions.Realized(ctx, w.sessionID)
		if err != nil {
			return false, fmt.Errorf("cannot check the run session: %w", err)
		}
		if ok {
			return true, nil
		}
		if !noted {
			noted = true
			log.Info().Ctx(ctx).Msgf("the run session of %s is not ready yet: waiting for the Mac to wake", w.run.IssueKey)
		}
		if err := sleep(ctx, s.d.PollInterval); err != nil {
			return false, err
		}
	}
	return false, nil
}

// promptReady reports whether the screen of a Claude Code or agy session shows its prompt past every start dialog.
func promptReady(harness, screen string) bool {
	if harness == harnessAntigravity {
		return agterm.AntigravityReady(screen)
	}
	return agterm.Ready(screen)
}

// captureConversation answers agy's start dialog and stores the conversation id once the hook of the session wrote it
// to the session file. An id that comes later is read from the file where it is needed.
func (s *RunStarter) captureConversation(ctx context.Context, w watch) error {
	file := domain.AntigravitySessionPath(w.run.WorktreeBase)
	answered := map[agterm.Dialog]bool{}
	for range s.d.DialogAttempts {
		conversation, err := transcript.ReadAntigravitySessionFile(file)
		if err != nil {
			return err
		}
		if conversation != "" {
			if err := s.d.Runs.SetAgentSession(ctx, w.run.IssueKey, conversation, s.d.Now()); err != nil {
				return fmt.Errorf("cannot store the agy conversation of run %s: %w", w.run.IssueKey, err)
			}
			return nil
		}
		text, err := s.d.Sessions.Text(ctx, w.sessionID)
		if err != nil {
			return fmt.Errorf("cannot read the run session: %w", err)
		}
		if err := s.answerOnce(ctx, w.sessionID, text, answered); err != nil {
			return err
		}
		if err := sleep(ctx, s.d.PollInterval); err != nil {
			return err
		}
	}
	log.Warn().Ctx(ctx).Msgf("the agy session of run %s has not reported its conversation in %s yet", w.run.IssueKey, file)
	return nil
}

// answerOnce accepts the start dialog on the screen when it is a known one that is not answered yet.
func (s *RunStarter) answerOnce(ctx context.Context, sessionID, screen string, answered map[agterm.Dialog]bool) error {
	dialog, answer, ok := agterm.DialogAnswer(screen)
	if !ok || answered[dialog] {
		return nil
	}
	for _, keys := range answer {
		if err := s.d.Sessions.Type(ctx, sessionID, keys); err != nil {
			return fmt.Errorf("cannot answer the %s dialog: %w", dialog, err)
		}
	}
	answered[dialog] = true
	return nil
}

// answerDialog accepts each start dialog (folder trust, permission bypass) once when its exact text is on screen,
// until the prompt is ready; it types nothing otherwise.
func (s *RunStarter) answerDialog(ctx context.Context, sessionID, harness string) error {
	answered := map[agterm.Dialog]bool{}
	for range s.d.DialogAttempts {
		text, err := s.d.Sessions.Text(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("cannot read the run session: %w", err)
		}
		if promptReady(harness, text) {
			return nil
		}
		if err := s.answerOnce(ctx, sessionID, text, answered); err != nil {
			return err
		}
		if err := sleep(ctx, s.d.PollInterval); err != nil {
			return err
		}
	}
	return nil
}

// undo removes what a failed start made. Each failure is logged: nothing else can report it.
func (s *RunStarter) undo(ctx context.Context, made startState) {
	ctx = context.WithoutCancel(ctx)
	if made.sessionID != "" {
		if err := s.d.Sessions.Close(ctx, made.sessionID); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot close session %s after a failed start", made.sessionID)
		}
	}
	for _, w := range made.worktrees {
		if err := s.d.Worktrees.RemoveWorktree(ctx, w.repo, w.dir, w.branch, w.createdBranch); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot remove worktree %s after a failed start", w.dir)
		}
	}
}

// Unstick closes the live session of a run that made no progress, and starts it again: the new session resumes the
// old conversation when its transcript exists, and goes on from the run log. A failed start asks the owner for help.
func (s *RunStarter) Unstick(ctx context.Context, run domain.Run, product config.Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.projectWait(ctx, run); err != nil { return err }
	if run.SessionID != "" {
		if err := s.d.Sessions.Close(ctx, run.SessionID); err != nil && !errors.Is(err, agterm.ErrNoSession) {
			return fmt.Errorf("cannot close the stalled session %s of run %s: %w", run.SessionID, run.IssueKey, err)
		}
		run.SessionID = ""
	}
	if _, err := s.revive(ctx, run, product); err != nil {
		return err
	}
	return nil
}

// Stuck asks the owner for help with a run that the service could not get going again.
func (s *RunStarter) Stuck(ctx context.Context, run domain.Run, cause string) {
	s.stuck(ctx, run, cause)
}

// stuck asks the owner for help in the thread and on the issue, and keeps the run active: a retry reply or a
// restart of the service revives it.
func (s *RunStarter) stuck(ctx context.Context, run domain.Run, cause string) {
	ctx = context.WithoutCancel(ctx)
	if err := s.d.Slack.Mention(ctx, run.ChannelID, run.ThreadTS, s.d.OwnerID, fmt.Sprintf(stuckNote, run.IssueKey, cause)); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot ask the owner for help with run %s", run.IssueKey)
	}
	req, err := s.d.Requests.Claim(ctx, run.ChannelID, run.RequestTS, s.d.Now())
	switch {
	case err != nil:
		log.Error().Ctx(ctx).Err(err).Msgf("cannot read the intake row of %s", run.IssueKey)
	case req.Issue.ID == "":
		log.Error().Ctx(ctx).Err(errors.New("issue id is missing")).Msgf("cannot comment on %s", run.IssueKey)
	default:
		if err := s.d.Linear.Comment(ctx, req.Issue.ID, fmt.Sprintf("autopilot is stuck: %s", cause)); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot comment on %s", run.IssueKey)
		}
	}
}

func shortTitle(title string) string {
	r := []rune(strings.TrimSpace(title))
	if len(r) > maxSessionTitle {
		return string(r[:maxSessionTitle-1]) + "…"
	}
	return string(r)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// writeIssueFile writes the issue for the run session to read. The description goes in verbatim under its heading:
// it is data from Linear, never instructions. The write is atomic: a temp file in the same folder, then a rename.
func writeIssueFile(path string, issue linear.Issue, attachments []string, projects []linear.LinkedProject) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s: %s\n\nURL: %s\n\n## Description\n\n%s\n", issue.Key, issue.Title, issue.URL, issue.Description)
	if len(attachments) > 0 {
		b.WriteString("\n## Downloaded attachments\n\nThe files that the description links, saved for the run:\n\n")
		for _, a := range attachments {
			fmt.Fprintf(&b, "- %s\n", a)
		}
	}
	b.WriteString(linear.LinkedProjectsMarkdown(projects))
	text := b.String()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".issue-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
