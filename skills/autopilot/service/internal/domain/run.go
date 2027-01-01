package domain

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// RunsFolder is the folder of the workspace folder that holds the worktrees of the runs.
const RunsFolder = ".autopilot-runs"

// the harnesses that a run session can run in
const (
	HarnessClaude      = "claude"
	HarnessOpenCode    = "opencode"
	HarnessAntigravity = "antigravity"
)

type IssueKey string

// ControlRoomKey identifies the control room in run_harness_segment history.
const ControlRoomKey IssueKey = "auto-main"

type HarnessSegment struct {
	ID           int64
	IssueKey     IssueKey
	Seq          int
	Harness      string
	Provider     string
	Model        string
	AgentSession string
	Phase        string
	Trigger      string
	DecisionID   string
	StartedAt    time.Time
	EndedAt      time.Time
}

// Phase names come from the status map of the workspace registry, so the store holds them as text.
type Phase string

type Loop string

const (
	LoopGate   Loop = "gate"
	LoopReview Loop = "review"
	LoopPR     Loop = "pr"
	// LoopResume counts the owner resumes of a blocked run; it is never reset.
	LoopResume Loop = "resume"
	// LoopOwner marks owner feedback that reached the run after its last loop-back: the next loop-back is the
	// owner's fix round and does not count against the loop cap.
	LoopOwner Loop = "owner"
)

type Run struct {
	IssueKey      IssueKey
	Product       string
	ChannelID     string
	RequestTS     string
	ThreadTS      string
	CardTS        string
	SessionID     string
	// AgentSession is the native session of the run session, which a new run session resumes: the Claude Code session,
	// or the Antigravity conversation once its hook reported it; empty in OpenCode.
	AgentSession  string
	// Harness is the harness of the newest run session; empty for a run from before the record.
	Harness string
	// Provider is the OpenCode provider whose per-role models the run uses, kept from its first OpenCode start;
	// empty before that and in Claude Code.
	Provider      string
	// Model is the OpenCode session model (provider/model#variant) of the run, kept from its first OpenCode start.
	Model         string
	WorktreeBase  string
	Phase         Phase
	PreviousPhase Phase
	LastPostAt    time.Time
	EndedAt       time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
	IssueCreatedAt time.Time
	Pause         Pause
	// PauseHit is set when a step of the paused run was refused: its session then waits for a line to go on.
	PauseHit bool
	// PausedPIDs are the processes the resource watch stopped; they get SIGCONT when the run goes on or ends.
	PausedPIDs []int
	// Priority is the Linear priority of the issue: a run with a higher one gets the QA lane first.
	Priority Priority
	// Aside is set when the run cannot finish now: the scheduler skips it until the aside ends.
	Aside Aside
}

// Aside records a run set aside: it holds no project barrier, no QA lane place and no session until Until, or until
// the owner replies in its thread when Until is zero.
type Aside struct {
	At     time.Time
	Until  time.Time
	Reason string
}

// Set reports whether the run is set aside.
func (a Aside) Set() bool {
	return !a.At.IsZero()
}

// ForOwner reports whether only the owner's reply ends the aside.
func (a Aside) ForOwner() bool {
	return a.Set() && a.Until.IsZero()
}

// Due reports whether the aside time ended at now.
func (a Aside) Due(now time.Time) bool {
	return a.Set() && !a.Until.IsZero() && !now.Before(a.Until)
}

// AntigravitySessionFile is the file of the run folder that the hook of an agy run session writes the conversation id
// to; the launcher names it in AGY_SESSION_FILE, since agy cannot take a conversation id chosen up front.
const AntigravitySessionFile = "agy-session"

// AntigravitySessionPath is the agy session file of the run whose worktrees are in base.
func AntigravitySessionPath(base string) string {
	return filepath.Join(base, "run", AntigravitySessionFile)
}

// NativeHarness is the harness whose transcripts hold the run's work. A run from before the harness record ran in
// Claude Code when it has an agent session, else in OpenCode.
func (r Run) NativeHarness() string {
	switch {
	case r.Harness != "":
		return r.Harness
	case r.AgentSession != "":
		return HarnessClaude
	default:
		return HarnessOpenCode
	}
}

// Priority is a Linear issue priority, with Linear's numbers: 0 none, 1 urgent, 2 high, 3 medium, 4 low.
type Priority int

const (
	PriorityNone   Priority = 0
	PriorityUrgent Priority = 1
	PriorityHigh   Priority = 2
	PriorityMedium Priority = 3
	PriorityLow    Priority = 4
)

var priorityNames = map[Priority]string{
	PriorityNone: "none", PriorityUrgent: "urgent", PriorityHigh: "high", PriorityMedium: "medium", PriorityLow: "low",
}

// ParsePriority reads a priority name: none, urgent, high, medium or low.
func ParsePriority(name string) (Priority, error) {
	for p, n := range priorityNames {
		if n == name {
			return p, nil
		}
	}
	return PriorityNone, fmt.Errorf("priority %q: %w", name, ErrInvalidPriority)
}

// ErrInvalidPriority refuses a priority name or number that Linear does not have.
var ErrInvalidPriority = errors.New("not a priority: use urgent, high, medium, low or none")

// PriorityOf checks a priority number that Linear sent.
func PriorityOf(n int) (Priority, error) {
	if _, ok := priorityNames[Priority(n)]; !ok {
		return PriorityNone, fmt.Errorf("priority %d: %w", n, ErrInvalidPriority)
	}
	return Priority(n), nil
}

func (p Priority) String() string {
	return priorityNames[p]
}

// Before says whether p comes first in the QA lane: urgent, high, medium, low, then none.
func (p Priority) Before(other Priority) bool {
	rank := func(p Priority) int {
		if p == PriorityNone {
			return 5
		}
		return int(p)
	}
	return rank(p) < rank(other)
}

// Pause is how the resource watch holds a run while the device is short of memory or CPU. It is not a phase: the
// phase and the Linear status stay as they are.
type Pause string

const (
	PauseNone Pause = ""
	// PauseStep refuses the run's next step; the step that runs now goes on to its end.
	PauseStep Pause = "step"
	// PauseFrozen stops every process of the run at once (SIGSTOP).
	PauseFrozen Pause = "frozen"
	// PauseLane makes the run wait for the QA lane: the device runs one QA or test step at a time, and none while an
	// owner's test runs. Its session still lives.
	PauseLane Pause = "lane"
	// PauseParked is a run that waits for the QA lane with its session closed and its processes ended, so their
	// memory is free. The session starts again from its transcript when the lane is free.
	PauseParked Pause = "parked"
	// active work resumes beside confirmed runtime capacity or after the test; inactive phases keep their normal trigger.
	PauseTest Pause = "test"
	// PauseAside is a run set aside (Run.Aside): its session is closed and its processes ended until the aside ends.
	PauseAside Pause = "aside"
)

// Frozen reports whether the processes of the run are stopped.
func (p Pause) Frozen() bool {
	return p == PauseFrozen
}

// SessionClosed reports whether the pause closed the run's session; the resume starts it again.
func (p Pause) SessionClosed() bool {
	return p == PauseParked || p == PauseTest || p == PauseAside
}

// WaitsForLane reports whether the run waits for the QA lane.
func (p Pause) WaitsForLane() bool {
	return p == PauseLane || p == PauseParked || p == PauseTest
}

// RedBase binds a repo's red proof to two SHAs: the commit before QA's tests and the commit that adds them.
// TestIDs are the JUnit ids that failed by assertion on the base; the gate needs them to pass on the head.
// QAFiles and CriteriaTests are frozen at the proof, so a later edit of the run's files cannot move what the
// gate compares. ReProofs lists every re-proof with the QA test files it changed, for the PR.
// manual-only records use BaseSHA for the initial clean checkpoint and TestsSHA for the latest acceptance checkpoint, not a tests commit.
// UpstreamTestIDs are TestIDs that an earlier proof proved red but that pass on a red base after a merge, because
// the merged default branch commit UpstreamSHA already delivers them; their CriteriaTests rows keep the red proof.
type RedBase struct {
	Repo            string
	BaseSHA         string
	TestsSHA        string
	TestIDs         []string
	QAFiles         []string
	CriteriaTests   []CriterionTest
	ReProofs        []string
	UpstreamSHA     string
	UpstreamTestIDs []string
}

func (r RedBase) ManualOnly() bool {
	if r.BaseSHA == "" || r.TestsSHA == "" || len(r.TestIDs) != 0 || len(r.QAFiles) != 0 || len(r.CriteriaTests) == 0 {
		return false
	}
	for _, claim := range r.CriteriaTests {
		if claim.Requirement != "manual" || claim.CriterionID == "" || claim.Manual == "" || len(claim.ManualCases) == 0 ||
			claim.ID != "" || claim.JUnitName != "" || claim.File != "" || claim.Proof != "" || claim.BaselineSHA != "" {
			return false
		}
	}
	return true
}

type CriterionTest struct {
	Fixture *FixtureCheckpoint `json:"fixture,omitempty"`
	ID        string `json:"id"`
	JUnitName string `json:"junit_name"`
	File      string `json:"file"`
	OwnedTest string `json:"owned_test,omitempty"`
	CriterionID string `json:"criterion_id,omitempty"`
	Proof string `json:"proof,omitempty"`
	BaselineSHA string `json:"baseline_sha,omitempty"`
	HasInputs bool `json:"has_inputs,omitempty"`
	// requirement-only entries freeze manual obligations and pending integrations in the existing JSON proof list.
	Requirement string `json:"requirement,omitempty"`
	Manual string `json:"manual,omitempty"`
	ManualCases map[string][]string `json:"manual_cases,omitempty"`
}

// PRWatch is the poll state of one PR. State is open, merged or closed. LastCommentID is the time (RFC3339) of the
// newest feedback already pointed at the run session; only feedback newer than it is new. ConflictSHA is the head
// commit whose conflict with the base branch was pointed at the run session; a new head that conflicts points again.
type PRWatch struct {
	State         string
	LastCommentID string
	ConflictSHA   string
	CheckedAt     time.Time
}

// DeployState is where the deploy of a merged repo stands. It is empty for a repo that a person deploys by hand and
// for a merge from before the deploy watch; it is pending while the watch waits for the merge to go live, deployed
// when it is live, and faulted when the deploy is stuck and the fault went to the control room: the watch then waits
// for a fix on the default branch. A stuck deploy from before the fault hand-off is failed, skipped or unseen.
type DeployState string

const (
	DeployPending  DeployState = "pending"
	DeployDeployed DeployState = "deployed"
	DeployFailed   DeployState = "failed"
	DeploySkipped  DeployState = "skipped"
	DeployFaulted  DeployState = "faulted"
)

// Watched is true while the deploy watch still waits for the merge to go live.
func (s DeployState) Watched() bool {
	return s == DeployPending || s == DeployFaulted
}

// Merge is what the PR watch stores when the PR of a repo is merged: the PR's branch and merge commit. RetriedAt is
// when the deploy watch re-ran the failed jobs of the merge's CI run; it is zero before that.
type Merge struct {
	Branch      string
	SHA         string
	DeployState DeployState
	At          time.Time
	RetriedAt   time.Time
	// BuildSkipped is true when the merge commit carried the skip-build marker of a batch merge.
	BuildSkipped bool
}

// WaitsSince is when the deploy timeout starts: the rerun of the failed jobs, or else the merge.
func (m Merge) WaitsSince() time.Time {
	if m.RetriedAt.IsZero() {
		return m.At
	}
	return m.RetriedAt
}

// Failing is true when the deploy failed: it is faulted, or pending again after the rerun of its failed jobs.
func (m Merge) Failing() bool {
	return m.DeployState == DeployFaulted || (m.DeployState == DeployPending && !m.RetriedAt.IsZero())
}

// shortSHALength is the length of a short commit SHA, as git and GitHub show it.
const shortSHALength = 7

// ShortSHA is the merge commit in its short form.
func (m Merge) ShortSHA() string {
	return ShortSHA(m.SHA)
}

// ShortSHA is a commit SHA in its short form.
func ShortSHA(sha string) string {
	return sha[:min(len(sha), shortSHALength)]
}

// PendingDeploy is one merged repo whose deploy the deploy watch still waits for.
type PendingDeploy struct {
	Run  Run
	Repo RunRepo
}

type RunRepo struct {
	Migration *ProofMigrationGeneration `json:"migration,omitempty"`
	Fixture *FixtureGeneration `json:"fixture,omitempty"`
	Repo        string
	RedBaseSHA  string
	RedTestsSHA string
	RedTestIDs  []string
	// RedQAFiles, RedCriteriaTests and RedReProofs are the rest of the red proof, as RedBase holds them.
	RedQAFiles       []string
	RedCriteriaTests []CriterionTest
	RedReProofs      []string
	RedUpstreamSHA     string
	RedUpstreamTestIDs []string
	PRURL            string
	PRCard           PRCard
	Watch            PRWatch
	// MergeWanted is set when the owner's Merge click met a conflict: the PR watch merges the PR once the run has
	// resolved it.
	MergeWanted bool
	// MergeWantedSHA is the one head commit that an auto merge may merge; "" when the owner wanted the merge.
	MergeWantedSHA string
	// MergeWantedByOwner marks a MergeWantedSHA that the owner authorized (a Merge click or a merge request that
	// waits a batch window), so the PR watch merges it at that head with auto merge off too.
	MergeWantedByOwner bool
	// MergeWantedCatchUp marks an owner's MergeWantedSHA from a Merge click: a catch-up merge of that head that
	// passed the light merge gate may merge for it too. A merge request keeps its exact head.
	MergeWantedCatchUp bool
	Merge       Merge
	// Stack is the PR whose head branch is the base of this PR; zero when the base is the default branch.
	Stack StackParent
	// MergeAfter names the lower PR that the thread was told must merge first; "" when no such line was posted.
	MergeAfter string
}

// StackParent is the open PR that a stacked PR builds on: it merges first. IssueKey and PRURL are empty when no
// active run registered the PR of Branch.
type StackParent struct {
	IssueKey IssueKey
	PRURL    string
	Branch   string
}

// ID tells one parent from another: its PR, or its branch when no run registered it.
func (p StackParent) ID() string {
	if p.PRURL != "" {
		return p.PRURL
	}
	return p.Branch
}

// Name is the parent's issue key, or its branch when no run registered it.
func (p StackParent) Name() string {
	if p.IssueKey == "" {
		return p.Branch
	}
	return string(p.IssueKey)
}

// Label is Name with the parent's PR.
func (p StackParent) Label() string {
	if p.PRURL == "" {
		return p.Name()
	}
	return fmt.Sprintf("%s (%s)", p.Name(), p.PRURL)
}

// PRCard is the posted Slack card of a repo's PR: its message ts and its text, so the card can be redrawn.
type PRCard struct {
	TS   string
	Text string
}
