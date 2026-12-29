package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/antigravity"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/opencode"
)

type ISwitchSessions interface {
	ISessions
	Rename(ctx context.Context, sessionID, name string) error
}

type ISwitchGuard interface {
	LockRun(key domain.IssueKey) func()
}

type SwitchRecord struct {
	DecisionID    string
	WorkspaceBase string
	RunID         string
	FromHarness   string
	ToHarness     string
	FromProvider  string
	ToProvider    string
	Phase         string
	Trigger       string
	Reason        string
	OK            bool
}

type SwitchHarnessData struct {
	Key      domain.IssueKey
	To       string
	Provider string
	Model    string
	Auto     bool
	Phase    string
	Trigger  string
	Reason   string
}

type SwitchHarnessResult struct {
	Switched   bool
	From       string
	To         string
	Provider   string
	Model      string
	DecisionID string
	Message    string
}

type HarnessSwitcherData struct {
	Starter         *RunStarter
	SettingsDir     string
	WorkspaceFolder string
	AgtermWorkspace string
	Runs            IStartRuns
	Segments        IHarnessSegments
	Steps           IStallSteps
	Guard           ISwitchGuard
	Sessions        ISwitchSessions
	SignedIn        func(ctx context.Context, provider string) error
	Providers       func() (opencode.Providers, error)
	EnsureAgy       func() (string, error)
	ClaudeReady     func(ctx context.Context) error
	EvaluateHarness func(ctx context.Context, req HarnessEvalRequest) (HarnessEvalResult, error)
	RecordSwitch    func(ctx context.Context, rec SwitchRecord) error
	Now             func() time.Time
}

type HarnessSwitcher struct {
	d HarnessSwitcherData
}

func NewHarnessSwitcher(d HarnessSwitcherData) *HarnessSwitcher {
	if d.Now == nil {
		d.Now = time.Now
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
	return &HarnessSwitcher{d: d}
}

func normalizeServiceHarness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code":
		return harnessClaude
	case "opencode":
		return harnessOpenCode
	case "antigravity", "agy":
		return harnessAntigravity
	default:
		return ""
	}
}

func evalHarnessName(serviceHarness string) string {
	if serviceHarness == harnessClaude {
		return "claude-code"
	}
	return serviceHarness
}

// switchTriggers are the causes a switch may name; the run log and the switch records hold no other.
var switchTriggers = []string{"manual", "boundary", "idle", "quota"}

const maxSwitchReason = 300

var switchSecret = regexp.MustCompile(`xox[bp]-[A-Za-z0-9-]+|ghp_[A-Za-z0-9]+|github_pat_[A-Za-z0-9_]+|ATATT[A-Za-z0-9_-]+|AKIA[0-9A-Z]{16}|sk-[A-Za-z0-9_-]{16,}|-----BEGIN [A-Z ]*PRIVATE KEY-----`)

// cleanSwitchReason makes a reason one short run-log line: control characters become spaces, secrets are redacted.
func cleanSwitchReason(reason string) string {
	flat := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, reason)), " ")
	redacted := []rune(switchSecret.ReplaceAllString(flat, "[REDACTED]"))
	if len(redacted) > maxSwitchReason {
		redacted = redacted[:maxSwitchReason]
	}
	return string(redacted)
}

func (s *HarnessSwitcher) Switch(ctx context.Context, d SwitchHarnessData) (SwitchHarnessResult, error) {
	if d.Trigger != "" && !slices.Contains(switchTriggers, d.Trigger) {
		return SwitchHarnessResult{}, fmt.Errorf("unknown switch trigger %q: use one of %s", d.Trigger, strings.Join(switchTriggers, ", "))
	}
	d.Reason = cleanSwitchReason(d.Reason)
	if d.Key == domain.ControlRoomKey {
		return s.switchControlRoom(ctx, d)
	}
	return s.switchRun(ctx, d)
}

func (s *HarnessSwitcher) switchRun(ctx context.Context, d SwitchHarnessData) (SwitchHarnessResult, error) {
	if s.d.Starter == nil || s.d.Runs == nil || s.d.Segments == nil {
		return SwitchHarnessResult{}, errors.New("harness switching is not configured")
	}
	if s.d.Guard != nil {
		unlock := s.d.Guard.LockRun(d.Key)
		defer unlock()
	}
	s.d.Starter.mu.Lock()
	defer s.d.Starter.mu.Unlock()

	run, err := s.d.Runs.FindByKey(ctx, d.Key)
	if err != nil {
		return SwitchHarnessResult{}, err
	}
	if !run.EndedAt.IsZero() {
		return SwitchHarnessResult{}, fmt.Errorf("run %s has already ended", d.Key)
	}
	if s.d.Steps != nil && slices.Contains(s.d.Steps.Running(), d.Key) {
		return SwitchHarnessResult{}, fmt.Errorf("refused: red proof or gate is running for %s", d.Key)
	}
	if lock, err := s.d.Segments.HasLineageLock(ctx, d.Key); err != nil {
		return SwitchHarnessResult{}, err
	} else if lock != "" {
		return SwitchHarnessResult{}, fmt.Errorf("refused: %s binds %s to one harness", lock, d.Key)
	}

	curHarness := run.NativeHarness()
	curProvider := run.Provider
	if curProvider == "" {
		curProvider = defaultProviderForHarness(curHarness)
	}
	trigger := d.Trigger
	if trigger == "" {
		if d.Auto {
			trigger = "boundary"
		} else {
			trigger = "manual"
		}
	}
	phase := d.Phase
	if phase == "" {
		phase = string(run.Phase)
	}

	targetHarness := normalizeServiceHarness(d.To)
	targetProvider := strings.TrimSpace(d.Provider)
	targetModel := strings.TrimSpace(d.Model)
	decisionID := ""
	reason := strings.TrimSpace(d.Reason)

	if d.Auto {
		if s.d.EvaluateHarness == nil {
			return SwitchHarnessResult{Switched: false, From: curHarness, To: curHarness, Message: fmt.Sprintf("kept %s", curHarness)}, nil
		}
		evalRes, err := s.d.EvaluateHarness(ctx, HarnessEvalRequest{
			Caller:          "autopilot.switch",
			Scope:           "phase",
			WorkspaceBase:   s.d.WorkspaceFolder,
			RunID:           string(d.Key),
			Phase:           phase,
			Capability:      "code",
			Complexity:      "medium",
			Risk:            "medium",
			CurrentHarness:  evalHarnessName(curHarness),
			CurrentProvider: curProvider,
			LineageLocked:   false,
		})
		if err != nil {
			return SwitchHarnessResult{}, fmt.Errorf("cannot evaluate target harness: %w", err)
		}
		decisionID = evalRes.DecisionID
		if reason == "" {
			reason = evalRes.Reason
		}
		eff := normalizeServiceHarness(evalRes.EffectiveHarness)
		if evalRes.Mode != "enforce" || !evalRes.SwitchRecommended || eff == "" || (eff == curHarness && (evalRes.EffectiveProvider == "" || evalRes.EffectiveProvider == curProvider)) {
			return SwitchHarnessResult{
				Switched:   false,
				From:       curHarness,
				To:         curHarness,
				Provider:   curProvider,
				DecisionID: decisionID,
				Message:    fmt.Sprintf("kept %s", curHarness),
			}, nil
		}
		targetHarness = eff
		targetProvider = evalRes.EffectiveProvider
		targetModel = evalRes.EffectiveModel
	} else {
		if targetHarness == "" {
			return SwitchHarnessResult{}, fmt.Errorf("unsupported target harness %q", d.To)
		}
	}

	targetProvider, targetModel, err = s.prepareTarget(ctx, targetHarness, targetProvider, targetModel)
	if err != nil {
		s.recordSwitch(ctx, SwitchRecord{
			DecisionID: decisionID, WorkspaceBase: s.d.WorkspaceFolder, RunID: string(d.Key),
			FromHarness: curHarness, ToHarness: targetHarness, FromProvider: curProvider, ToProvider: targetProvider,
			Phase: phase, Trigger: trigger, Reason: err.Error(), OK: false,
		})
		return SwitchHarnessResult{}, err
	}

	if targetHarness == curHarness && (targetProvider == "" || targetProvider == curProvider) && (targetModel == "" || targetModel == run.Model) {
		return SwitchHarnessResult{
			Switched:   false,
			From:       curHarness,
			To:         curHarness,
			Provider:   curProvider,
			Model:      run.Model,
			DecisionID: decisionID,
			Message:    fmt.Sprintf("kept %s", curHarness),
		}, nil
	}

	now := s.d.Now()
	if err := s.d.Segments.CloseSegment(ctx, d.Key, now); err != nil {
		return SwitchHarnessResult{}, err
	}
	if err := s.d.Segments.SwitchRunHarness(ctx, d.Key, targetHarness, targetProvider, targetModel, now); err != nil {
		return SwitchHarnessResult{}, err
	}
	if curHarness == harnessAntigravity && run.WorktreeBase != "" {
		if err := os.Remove(domain.AntigravitySessionPath(run.WorktreeBase)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot remove stale agy-session file for %s", d.Key)
		}
	}
	if _, err := s.d.Segments.StartSegment(ctx, domain.HarnessSegment{
		IssueKey:   d.Key,
		Harness:    targetHarness,
		Provider:   targetProvider,
		Model:      targetModel,
		Phase:      phase,
		Trigger:    trigger,
		DecisionID: decisionID,
		StartedAt:  now,
	}); err != nil {
		return SwitchHarnessResult{}, err
	}
	if run.WorktreeBase != "" {
		note := fmt.Sprintf("- harness switched: %s -> %s (trigger: %s, reason: %s)", curHarness, targetHarness, trigger, cleanSwitchReason(reason))
		if err := appendLine(filepath.Join(run.WorktreeBase, runFolder, "run-log.md"), note); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot append switch note to run-log.md of %s", d.Key)
		}
	}
	oldSession := run.SessionID
	if oldSession != "" {
		if err := s.d.Starter.d.Sessions.Close(ctx, oldSession); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot close old %s session %s of %s", curHarness, oldSession, d.Key)
		}
	}
	updated, err := s.d.Runs.FindByKey(ctx, d.Key)
	if err != nil {
		return SwitchHarnessResult{}, err
	}
	product, err := runProject(s.d.Starter.d.Registry, updated)
	if err != nil {
		return SwitchHarnessResult{}, err
	}
	made := startState{resume: false}
	if err := s.d.Starter.launch(ctx, updated, product, &made); err != nil {
		s.d.Starter.undo(ctx, made)
		s.recordSwitch(ctx, SwitchRecord{
			DecisionID: decisionID, WorkspaceBase: s.d.WorkspaceFolder, RunID: string(d.Key),
			FromHarness: curHarness, ToHarness: targetHarness, FromProvider: curProvider, ToProvider: targetProvider,
			Phase: phase, Trigger: trigger, Reason: err.Error(), OK: false,
		})
		return SwitchHarnessResult{}, fmt.Errorf("cannot launch %s in %s: %w", d.Key, targetHarness, err)
	}
	s.recordSwitch(ctx, SwitchRecord{
		DecisionID: decisionID, WorkspaceBase: s.d.WorkspaceFolder, RunID: string(d.Key),
		FromHarness: curHarness, ToHarness: targetHarness, FromProvider: curProvider, ToProvider: targetProvider,
		Phase: phase, Trigger: trigger, Reason: reason, OK: true,
	})
	return SwitchHarnessResult{
		Switched:   true,
		From:       curHarness,
		To:         targetHarness,
		Provider:   targetProvider,
		Model:      targetModel,
		DecisionID: decisionID,
		Message:    fmt.Sprintf("switched %s -> %s", curHarness, targetHarness),
	}, nil
}

func (s *HarnessSwitcher) switchControlRoom(ctx context.Context, d SwitchHarnessData) (SwitchHarnessResult, error) {
	if s.d.Sessions == nil || s.d.SettingsDir == "" {
		return SwitchHarnessResult{}, errors.New("control room switching is not configured")
	}
	if s.d.Starter != nil {
		s.d.Starter.mu.Lock()
		defer s.d.Starter.mu.Unlock()
	}
	oldID, err := s.d.Sessions.SessionByName(ctx, s.d.AgtermWorkspace, controlSession)
	if err != nil {
		return SwitchHarnessResult{}, fmt.Errorf("cannot find %s: %w", controlSession, err)
	}
	curHarness, err := s.d.Sessions.Harness(ctx, oldID)
	if err != nil {
		return SwitchHarnessResult{}, fmt.Errorf("cannot detect %s harness: %w", controlSession, err)
	}
	curProvider := defaultProviderForHarness(curHarness)
	trigger := d.Trigger
	if trigger == "" {
		if d.Auto {
			trigger = "idle"
		} else {
			trigger = "manual"
		}
	}
	targetHarness := normalizeServiceHarness(d.To)
	targetProvider := strings.TrimSpace(d.Provider)
	targetModel := strings.TrimSpace(d.Model)
	decisionID := ""
	reason := strings.TrimSpace(d.Reason)

	if d.Auto {
		if s.d.EvaluateHarness == nil {
			return SwitchHarnessResult{Switched: false, From: curHarness, To: curHarness, Message: fmt.Sprintf("kept %s", curHarness)}, nil
		}
		evalRes, err := s.d.EvaluateHarness(ctx, HarnessEvalRequest{
			Caller:          "autopilot.control-room",
			Scope:           "main",
			WorkspaceBase:   s.d.WorkspaceFolder,
			RunID:           string(domain.ControlRoomKey),
			Phase:           "control-room",
			TaskDomain:      "control-room",
			Capability:      "execute",
			Complexity:      "medium",
			Risk:            "medium",
			CurrentHarness:  evalHarnessName(curHarness),
			CurrentProvider: curProvider,
		})
		if err != nil {
			return SwitchHarnessResult{}, fmt.Errorf("cannot evaluate control room harness: %w", err)
		}
		decisionID = evalRes.DecisionID
		if reason == "" {
			reason = evalRes.Reason
		}
		eff := normalizeServiceHarness(evalRes.EffectiveHarness)
		if evalRes.Mode != "enforce" || !evalRes.SwitchRecommended || eff == "" || (eff == curHarness && (evalRes.EffectiveProvider == "" || evalRes.EffectiveProvider == curProvider)) {
			return SwitchHarnessResult{
				Switched:   false,
				From:       curHarness,
				To:         curHarness,
				Provider:   curProvider,
				DecisionID: decisionID,
				Message:    fmt.Sprintf("kept %s", curHarness),
			}, nil
		}
		targetHarness = eff
		targetProvider = evalRes.EffectiveProvider
		targetModel = evalRes.EffectiveModel
	} else if targetHarness == "" {
		return SwitchHarnessResult{}, fmt.Errorf("unsupported target harness %q", d.To)
	}

	targetProvider, targetModel, err = s.prepareTarget(ctx, targetHarness, targetProvider, targetModel)
	if err != nil {
		return SwitchHarnessResult{}, err
	}
	if targetHarness == curHarness && (targetProvider == "" || targetProvider == curProvider) && targetModel == "" {
		return SwitchHarnessResult{Switched: false, From: curHarness, To: curHarness, Message: fmt.Sprintf("kept %s", curHarness)}, nil
	}

	command, err := s.controlRoomCommand(ctx, targetHarness, targetProvider, targetModel)
	if err != nil {
		return SwitchHarnessResult{}, err
	}
	if err := writeControlSettings(s.d.SettingsDir, targetHarness, targetProvider, targetModel); err != nil {
		return SwitchHarnessResult{}, err
	}
	newID, err := s.d.Sessions.NewSession(ctx, agterm.NewSessionData{
		After:   oldID,
		Cwd:     s.d.WorkspaceFolder,
		Name:    "autopilot switch",
		Command: command,
	})
	if err != nil {
		return SwitchHarnessResult{}, fmt.Errorf("cannot launch replacement %s in %s: %w", controlSession, targetHarness, err)
	}
	if err := s.d.Sessions.Rename(ctx, oldID, "autopilot closing"); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot rename old %s session %s", controlSession, oldID)
	}
	if err := s.d.Sessions.Rename(ctx, newID, controlSession); err != nil {
		return SwitchHarnessResult{}, fmt.Errorf("cannot rename replacement session %s to %s: %w", newID, controlSession, err)
	}
	if err := s.d.Sessions.MoveToTop(ctx, newID); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot move new %s session %s to top", controlSession, newID)
	}
	if err := s.d.Sessions.Close(ctx, oldID); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot close old %s session %s", controlSession, oldID)
	}
	now := s.d.Now()
	if s.d.Segments != nil {
		if _, segErr := s.d.Segments.StartSegment(ctx, domain.HarnessSegment{
			IssueKey:   domain.ControlRoomKey,
			Harness:    targetHarness,
			Provider:   targetProvider,
			Model:      targetModel,
			Phase:      "control-room",
			Trigger:    trigger,
			DecisionID: decisionID,
			StartedAt:  now,
		}); segErr != nil {
			log.Warn().Ctx(ctx).Err(segErr).Msg("cannot record control room harness segment")
		}
	}
	s.recordSwitch(ctx, SwitchRecord{
		DecisionID: decisionID, WorkspaceBase: s.d.WorkspaceFolder, RunID: string(domain.ControlRoomKey),
		FromHarness: curHarness, ToHarness: targetHarness, FromProvider: curProvider, ToProvider: targetProvider,
		Phase: "control-room", Trigger: trigger, Reason: reason, OK: true,
	})
	return SwitchHarnessResult{
		Switched:   true,
		From:       curHarness,
		To:         targetHarness,
		Provider:   targetProvider,
		Model:      targetModel,
		DecisionID: decisionID,
		Message:    fmt.Sprintf("switched %s -> %s", curHarness, targetHarness),
	}, nil
}

func (s *HarnessSwitcher) prepareTarget(ctx context.Context, harness, provider, model string) (string, string, error) {
	switch harness {
	case harnessOpenCode:
		if provider == "" {
			provider = opencode.ProviderOpenAI
		}
		if provider != opencode.ProviderOpenAI {
			providers, err := s.d.Providers()
			if err != nil {
				return "", "", fmt.Errorf("cannot load OpenCode providers: %w", err)
			}
			if err := providers.Check(provider); err != nil {
				return "", "", err
			}
			profile, err := providers.Profile(provider)
			if err != nil {
				return "", "", err
			}
			if profile.Provider != "" {
				if err := s.d.SignedIn(ctx, profile.Provider); err != nil {
					return "", "", err
				}
			}
		} else if err := s.d.SignedIn(ctx, opencode.ProviderOpenAI); err != nil {
			return "", "", err
		}
		if model != "" && !strings.HasPrefix(model, fmt.Sprintf("%s/", provider)) {
			model = ""
		}
		return provider, model, nil
	case harnessAntigravity:
		if _, err := s.d.EnsureAgy(); err != nil {
			return "", "", fmt.Errorf("antigravity is not ready: %w", err)
		}
		if strings.Contains(model, "/") {
			model = ""
		}
		return "", model, nil
	case harnessClaude:
		if s.d.ClaudeReady != nil {
			if err := s.d.ClaudeReady(ctx); err != nil {
				return "", "", err
			}
		}
		if strings.Contains(model, "/") {
			model = ""
		}
		return "", model, nil
	default:
		return "", "", fmt.Errorf("unsupported harness %q", harness)
	}
}

func (s *HarnessSwitcher) controlRoomCommand(ctx context.Context, harness, provider, model string) (string, error) {
	switch harness {
	case harnessOpenCode:
		var profile opencode.Profile
		if provider != "" && provider != opencode.ProviderOpenAI {
			providers, err := s.d.Providers()
			if err != nil {
				return "", err
			}
			profile, err = providers.Profile(provider)
			if err != nil {
				return "", err
			}
		}
		if model != "" && strings.HasPrefix(model, fmt.Sprintf("%s/", provider)) {
			profile.Model = model
		}
		return opencode.StartLine(profile, "/autopilot"), nil
	case harnessAntigravity:
		ensure, err := s.d.EnsureAgy()
		if err != nil {
			return "", err
		}
		file := filepath.Join(s.d.SettingsDir, domain.AntigravitySessionFile)
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return antigravity.Line(antigravity.LineData{
			Ensure:      ensure,
			SessionFile: file,
			Model:       antigravity.Model(model),
			Trusted:     antigravity.Trusted(s.d.WorkspaceFolder),
			Prompt:      "/autopilot",
		})
	case harnessClaude:
		return "claude --dangerously-skip-permissions '/autopilot'", nil
	default:
		return "", fmt.Errorf("unsupported harness %q", harness)
	}
}

func writeControlSettings(settingsDir, harness, provider, model string) error {
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		return fmt.Errorf("cannot prepare settings folder: %w", err)
	}
	if err := writeAtomic(filepath.Join(settingsDir, "harness"), harness+"\n"); err != nil {
		return err
	}
	if harness == harnessOpenCode {
		if provider != "" {
			if err := writeAtomic(filepath.Join(settingsDir, "provider"), provider+"\n"); err != nil {
				return err
			}
		}
		if model != "" {
			if err := writeAtomic(filepath.Join(settingsDir, "model"), model+"\n"); err != nil {
				return err
			}
		} else {
			_ = os.Remove(filepath.Join(settingsDir, "model"))
		}
	} else {
		_ = os.Remove(filepath.Join(settingsDir, "provider"))
		if model != "" {
			if err := writeAtomic(filepath.Join(settingsDir, "model"), model+"\n"); err != nil {
				return err
			}
		} else {
			_ = os.Remove(filepath.Join(settingsDir, "model"))
		}
	}
	return nil
}

func writeAtomic(path, content string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("cannot update %s: %w", path, err)
	}
	return nil
}

func defaultProviderForHarness(harness string) string {
	switch harness {
	case harnessClaude:
		return "anthropic"
	case harnessAntigravity:
		return "google"
	case harnessOpenCode:
		return opencode.ProviderOpenAI
	default:
		return ""
	}
}

func (s *HarnessSwitcher) recordSwitch(ctx context.Context, rec SwitchRecord) {
	if s.d.RecordSwitch == nil {
		return
	}
	if err := s.d.RecordSwitch(ctx, rec); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot log harness switch for %s", rec.RunID)
	}
}
