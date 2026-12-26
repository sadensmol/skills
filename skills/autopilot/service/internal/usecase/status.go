package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/engine"
	"github.com/sadensmol/autopilot/internal/git"
	"github.com/sadensmol/autopilot/internal/transcript"
)

const (
	donePhase     = "done"
	canceledPhase = "canceled"
)

// IStatusSlack is the part of the Slack poster that status moves use.
type IStatusSlack interface {
	Thread(ctx context.Context, channelID, threadTS, text string) error
}

// IStatusRuns is the part of the run store that status moves use.
type IStatusRuns interface {
	ListActive(ctx context.Context) ([]domain.Run, error)
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	SetPause(ctx context.Context, key domain.IssueKey, pause domain.Pause, pids []int, now time.Time) error
	SetPauseHit(ctx context.Context, key domain.IssueKey, now time.Time) error
	SetPhase(ctx context.Context, key domain.IssueKey, phase domain.Phase, now time.Time) error
	SetLastPostAt(ctx context.Context, key domain.IssueKey, at time.Time) error
	IncLoop(ctx context.Context, key domain.IssueKey, loop domain.Loop, now time.Time) (int, error)
	Loops(ctx context.Context, key domain.IssueKey) (map[domain.Loop]int, error)
	ResetLoops(ctx context.Context, key domain.IssueKey, loops ...domain.Loop) error
	TakeOwnerRound(ctx context.Context, key domain.IssueKey) (bool, error)
}

// IOpenAsks tells whether a run waits on an ask.
type IOpenAsks interface {
	FindOpen(ctx context.Context, key domain.IssueKey) (domain.Ask, error)
}

// IRunGuard serialises the work on one run. The ask usecase holds the lock of a run while it
// opens or closes an ask; a status move takes the same lock, so both agree on who owns the Linear status.
type IRunGuard interface {
	LockRun(key domain.IssueKey) func()
}

type StatusData struct {
	// Channels copies the general run events to the project's other channels; nil means Slack only.
	Channels IBroadcast
	Registry config.Registry
	Projects IControlProjects
	// LoopCap is the count of gate or review loops a run may pass; the next loop blocks the run.
	LoopCap int
	Linear  IMirrorLinear
	Slack   IStatusSlack
	Runs    IStatusRuns
	Asks    IOpenAsks
	Guard   IRunGuard
	// Waker wakes the run session on a resume.
	Waker    IRunWaker
	Verdicts IPROpenVerdicts
	Review   func(context.Context, transcript.ReviewData) (domain.NativeAudit, error)
	Git      *git.Git
	Control  IControlRoom
	// Voice, Audio and VoiceReplies speak the next post of a run that owes a voice answer.
	Voice        IVoice
	Audio        IAudioSlack
	VoiceReplies *VoiceReplies
	Now          func() time.Time
}

// Status mirrors the phase of a run to Linear; the thread hears only of a blocked run.
type Status struct {
	d StatusData
}

func NewStatus(d StatusData) *Status {
	if d.Projects == nil { d.Projects = config.NewProjectStore(d.Registry) }
	return &Status{d: d}
}

// Move records the phase, counts the loop it closes and sets the Linear status. Only a move to blocked posts a
// thread line. The same phase twice changes nothing. While an ask is open the phase is recorded but Linear stays
// blocked: the ask owns that status and restores the status of the new phase when it closes.
// A blocked run, and the phases done and canceled, cannot be set through status.
func (s *Status) Move(ctx context.Context, key domain.IssueKey, phase string) error {
	if _, ok := s.d.Registry.Linear.Statuses[phase]; !ok {
		return fmt.Errorf("unknown phase %q: use one of %s", phase, strings.Join(s.phaseNames(), ", "))
	}
	if phase == donePhase || phase == canceledPhase {
		return fmt.Errorf("phase %q is not set by status: a merged PR ends a run as done and a cancel ends it as canceled", phase)
	}
	defer s.d.Guard.LockRun(key)()
	run, err := s.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return fmt.Errorf("run %s has ended", key)
	}
	if run.Phase == blockedPhase {
		return fmt.Errorf("run %s is blocked: its owner must resume it, so status cannot move it to %s", key, phase)
	}
	askOpen, err := s.askOpen(ctx, key)
	if err != nil {
		return err
	}
	if askOpen && phase == blockedPhase {
		return fmt.Errorf("run %s waits on an open ask: it cannot move to %s", key, blockedPhase)
	}
	if string(run.Phase) == phase {
		return s.waitForProject(ctx, run)
	}
	if phase == blockedPhase {
		// the thread line goes first: a failed post leaves the run unchanged, so a retry of the same move works
		line := fmt.Sprintf("⛔ %s is stuck. Resume it from the control room when it is fixed.", key)
		if err := s.postLine(ctx, run, line); err != nil {
			return err
		}
		broadcast(ctx, s.d.Channels, run.Product, line)
	}
	if err := s.d.Runs.SetPhase(ctx, key, domain.Phase(phase), s.d.Now()); err != nil {
		return fmt.Errorf("cannot set phase of run %s: %w", key, err)
	}
	loop, capped := closedLoop(string(run.Phase), phase)
	if string(run.Phase) == "review" && phase == "implementing" && s.isVerifiedCatchUpMerge(ctx, run) {
		loop, capped = "", false
	}
	if loop != "" {
		// owner feedback is no failed loop: the loop-back that answers it does not count against the cap
		owner, err := s.d.Runs.TakeOwnerRound(ctx, key)
		if err != nil {
			return err
		}
		if owner && capped {
			loop, capped = "", false
		}
	}
	count := 0
	if loop != "" {
		if count, err = s.d.Runs.IncLoop(ctx, key, loop, s.d.Now()); err != nil {
			return fmt.Errorf("cannot count loop: %w", err)
		}
	}
	if capped && count > s.d.LoopCap {
		return s.block(ctx, blockData{run: run, to: phase, loop: loop, count: count, askOpen: askOpen})
	}
	if !askOpen {
		s.mirror().setOrLog(ctx, run, phase)
	}
	run.Phase = domain.Phase(phase)
	return s.waitForProject(ctx, run)
}

func (s *Status) waitForProject(ctx context.Context, run domain.Run) error {
	if !slices.Contains([]domain.Phase{"implementing", "qa", "review"}, run.Phase) { return nil }
	active, err := s.d.Runs.ListActive(ctx)
	if err != nil { return fmt.Errorf("cannot check project completion for %s: %w", run.IssueKey, err) }
	why := projectBarrier(active, s.d.Projects, run)
	if why == "" { return nil }
	if run.Pause == domain.PauseNone || run.Pause == domain.PauseStep {
		if err := s.d.Runs.SetPause(ctx, run.IssueKey, domain.PauseLane, nil, s.d.Now()); err != nil {
			return fmt.Errorf("cannot retain the project wait of %s: %w", run.IssueKey, err)
		}
	}
	if err := s.d.Runs.SetPauseHit(ctx, run.IssueKey, s.d.Now()); err != nil {
		return fmt.Errorf("cannot record the project wait of %s: %w", run.IssueKey, err)
	}
	return fmt.Errorf("%w: %s", ErrLaneBusy, why)
}

type blockData struct {
	run     domain.Run
	to      string
	loop    domain.Loop
	count   int
	askOpen bool
}

// block stops a run whose loop passed the cap. The phase becomes blocked even while an ask is open:
// the ask keeps Linear blocked, and when it closes it restores the status of the phase, which is blocked.
func (s *Status) block(ctx context.Context, d blockData) error {
	if err := s.d.Runs.SetPhase(ctx, d.run.IssueKey, blockedPhase, s.d.Now()); err != nil {
		return fmt.Errorf("cannot block run %s: %w", d.run.IssueKey, err)
	}
	if s.d.Control != nil {
		runDir := engine.RunFolder(d.run.WorktreeBase)
		fault := fmt.Sprintf(
			"autopilot fault %s: %s loop ran %d times (cap %d) on %s -> %s and blocked the run; proof: %s; fix: inspect the run log and reports under %s, fix the root cause (service, skill, or run), and run autopilot resume %s (or cancel if unrecoverable)",
			d.run.IssueKey, d.loop, d.count, s.d.LoopCap, d.run.Phase, d.to, runDir, runDir, d.run.IssueKey,
		)
		if err := s.d.Control.Send(ctx, d.run.Product, fault); err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot send loop_cap fault of run %s to the control room", d.run.IssueKey)
		}
	}
	if !d.askOpen {
		s.mirror().setOrLog(ctx, d.run, blockedPhase)
	}
	line := fmt.Sprintf("⛔ %s is stuck: the %s loop ran %d times, the cap is %d. Resume it from the control room when it is fixed.",
		d.run.IssueKey, d.loop, d.count, s.d.LoopCap)
	if err := s.postLine(ctx, d.run, line); err != nil {
		return err
	}
	broadcast(ctx, s.d.Channels, d.run.Product, line)
	return nil
}

func (s *Status) isVerifiedCatchUpMerge(ctx context.Context, run domain.Run) bool {
	if s.d.Verdicts == nil || s.d.Review == nil || s.d.Git == nil || run.WorktreeBase == "" {
		return false
	}
	project, ok := s.d.Registry.Project(run.Product)
	if !ok {
		return false
	}
	reports, err := filepath.Glob(filepath.Join(engine.RunFolder(run.WorktreeBase), "reviewer-*.md"))
	if err != nil || len(reports) == 0 {
		return false
	}
	behind := false
	for _, repo := range project.Repos {
		dir := filepath.Join(run.WorktreeBase, repo.Name)
		info, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return false
		}
		state, err := s.d.Git.BaseState(ctx, dir, repo.DefaultBranch)
		if err != nil {
			return false
		}
		verdict, err := s.d.Verdicts.Latest(ctx, run.IssueKey, repo.Name)
		hasVerdict := true
		if errors.Is(err, domain.ErrNotFound) {
			hasVerdict = false
		} else if err != nil {
			return false
		}
		if !state.Ahead && !hasVerdict {
			continue
		}
		if !hasVerdict || !verdict.Passed() || verdict.SHA != state.Head {
			return false
		}
		passedReview := false
		for i := len(reports) - 1; i >= 0; i-- {
			if _, err := s.d.Review(ctx, transcript.ReviewData{
				Run:     run,
				Report:  reports[i],
				Repo:    repo.Name,
				SHA:     state.Head,
				Verdict: "PASS",
			}); err == nil {
				passedReview = true
				break
			}
		}
		if !passedReview {
			return false
		}
		if !state.BaseIsAncestor {
			behind = true
		}
	}
	return behind
}

// closedLoop names the loop a move from one phase to another closes, and whether the loop has a cap.
func closedLoop(from, to string) (loop domain.Loop, capped bool) {
	switch {
	case from == "qa" && to == "implementing":
		return domain.LoopGate, true
	case from == "review" && (to == "implementing" || to == "qa"):
		return domain.LoopReview, true
	case from == "pr" && to == "implementing":
		return domain.LoopPR, false
	}
	return "", false
}

// Post sends a plain thread line of a worker and resets the heartbeat timer. After a voice reply of the owner the
// line is also spoken into the thread.
func (s *Status) Post(ctx context.Context, key domain.IssueKey, note string) error {
	run, err := s.postNote(ctx, key, note)
	if err != nil {
		return err
	}
	// the speech runs outside the run lock: it can take minutes
	if s.d.VoiceReplies != nil && s.d.VoiceReplies.Take(key) {
		voiceAnswer{voice: s.d.Voice, slack: s.d.Slack, audio: s.d.Audio}.post(ctx, run.ChannelID, run.ThreadTS, note)
	}
	return nil
}

func (s *Status) postNote(ctx context.Context, key domain.IssueKey, note string) (domain.Run, error) {
	defer s.d.Guard.LockRun(key)()
	run, err := s.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return domain.Run{}, fmt.Errorf("cannot find run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return domain.Run{}, fmt.Errorf("run %s has ended", key)
	}
	return run, s.postLine(ctx, run, note)
}

func (s *Status) postLine(ctx context.Context, run domain.Run, text string) error {
	if err := s.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, text); err != nil {
		return fmt.Errorf("cannot post to the thread of run %s: %w", run.IssueKey, err)
	}
	if err := s.d.Runs.SetLastPostAt(ctx, run.IssueKey, s.d.Now()); err != nil {
		return fmt.Errorf("cannot store the post time of run %s: %w", run.IssueKey, err)
	}
	return nil
}

func (s *Status) askOpen(ctx context.Context, key domain.IssueKey) (bool, error) {
	_, err := s.d.Asks.FindOpen(ctx, key)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read the asks of run %s: %w", key, err)
	}
	return true, nil
}

func (s *Status) phaseNames() []string {
	names := make([]string, 0, len(s.d.Registry.Linear.Statuses))
	for name := range s.d.Registry.Linear.Statuses {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (s *Status) mirror() statusMirror {
	return statusMirror{linearMirror{linear: s.d.Linear, registry: s.d.Registry}}
}

// statusMirror sets a status where the phase is already stored, so a failed Linear call is logged and the next
// heartbeat repairs the status.
type statusMirror struct{ linearMirror }

func (m statusMirror) setOrLog(ctx context.Context, run domain.Run, phase string) {
	if err := m.set(ctx, run, phase); err != nil {
		log.Error().Ctx(ctx).Err(err).Msgf("cannot set the linear status of run %s for phase %s", run.IssueKey, phase)
	}
}
