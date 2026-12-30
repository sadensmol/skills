package socket

// one request and one response per connection, each a single JSON value.

// FileName is the socket file inside <workspace folder>/.workspace/autopilot/.
const FileName = "autopilot.sock"

const (
	VerbPing    = "ping"
	VerbPost    = "post"
	VerbStatus  = "status"
	VerbAsk     = "ask"
	VerbAskWait = "ask-wait"
	VerbRed     = "red"
	VerbProofMigrationState = "proof-migration-state"
	VerbProofMigrationReserve = "proof-migration-reserve"
	VerbProofMigrationAccept = "proof-migration-accept"
	VerbProofMigrationReview = "proof-migration-review"
	VerbFixtureAccept = "fixture-accept"
	VerbFixtureReplace = "fixture-replace"
	VerbFixturePrepare = "fixture-prepare"
	VerbFixtureReview = "fixture-review"
	VerbGate    = "gate"
	VerbBugCorrect = "bug-correct"
	VerbManualPolicyRefresh = "manual-policy-refresh"
	VerbComment = "comment"
	// VerbSubtask creates a child issue under the issue of a run.
	VerbSubtask = "subtask"
	VerbPR      = "pr"
	// VerbStackBase names the base branch of a run's new PR: the newest open autopilot PR of the repo, or its default branch.
	VerbStackBase = "stack-base"
	VerbCardsReconcile = "cards-reconcile"
	VerbManual  = "manual"
	VerbRework  = "rework"
	VerbPRTest  = "pr-test"
	VerbPRReview = "pr-review"
	VerbPRReviewStatus = "pr-review-status"
	VerbLocalReview = "local-review"
	VerbLocalReviewStatus = "local-review-status"
	VerbLocalReviewCheck = "local-review-check"
	VerbLocalReviewStop = "local-review-stop"
	VerbLocalReviewAdopt = "local-review-adopt"
	VerbLocalReviewApprove = "local-review-approve"
	VerbMerge = "merge"
	VerbPostDeploy = "post-deploy"
	VerbPostDeployDone = "post-deploy-done"
	VerbTestStop = "test-stop"
	VerbRuns    = "runs"
	VerbCancel  = "cancel"
	VerbResume  = "resume"
	// VerbFinish ends a run that changes no code, so no PR merge ends it.
	VerbFinish = "finish"
	VerbFix     = "merge-fix"
	// VerbTestAnswer and VerbTestBug are the control room's decision on one reply of a test thread.
	VerbTestAnswer = "test-answer"
	VerbTestBug    = "test-bug"
	// VerbRequestAnswer, VerbRequestTest and VerbRequestIssue are the control room's decision on one owner message.
	VerbRequestAnswer = "request-answer"
	VerbRequestTest   = "request-test"
	VerbRequestTestRetry = "request-test-retry"
	VerbRequestIssue  = "request-issue"
	// VerbRequestIssues lists the issues of an open request's project, so the control room finds work it repeats.
	VerbRequestIssues = "request-issues"
	// VerbRequestReopen hands a message that still waits for a decision to the control room again.
	VerbRequestReopen = "request-reopen"
	VerbChannelHistory = "channel-history"
	// VerbIssue shows one issue and its blockers.
	VerbIssue = "issue"
	// VerbStart starts a run on an existing issue from the control room, with no owner message.
	VerbStart = "start"
	// VerbPriority sets the Linear priority of a run's issue; the QA lane goes to the highest priority first.
	VerbPriority = "priority"
	// VerbRelate marks an issue as blocked by, or related to, another one.
	VerbRelate = "relate"
	// VerbIssueNew creates an issue in a registered project with no Slack request, and starts no run.
	VerbIssueNew = "issue-new"
	// VerbProjectPriority lists the project priorities, or sets one; they order the QA steps when memory is short.
	VerbProjectPriority = "project-priority"
	// VerbRestart waits until no red proof or gate runs, then makes serve exit, so the supervisor starts it again.
	VerbRestart = "restart"
	// VerbInbox waits for the lines of the control room, or of one run session: the service never types into a session.
	VerbInbox = "inbox"
	// VerbFault hands a fault that only the service side can fix from a run to the control room.
	VerbFault = "fault"
	// VerbTell hands the control room's line to a run session.
	VerbTell = "tell"
	// VerbHostWait records that a run waits for a host request the control room sent for it.
	VerbHostWait = "host-wait"
	// VerbWhatsAppGroup creates the WhatsApp group of a project and prints its id and invite link.
	VerbWhatsAppGroup = "whatsapp-group"
	// VerbSwitchHarness switches a run or auto-main cleanly to another harness.
	VerbSwitchHarness = "switch-harness"
	// VerbAside sets a run that cannot finish now aside: the scheduler skips it for a time, or until the owner replies.
	VerbAside = "aside"
	// VerbAsideEnd takes a run set aside back into the schedule.
	VerbAsideEnd = "aside-end"
)

// Verbs lists every verb the service knows; a verb without a handler answers "not implemented yet".
var Verbs = []string{
	VerbProofMigrationState, VerbProofMigrationReserve, VerbProofMigrationAccept, VerbProofMigrationReview,
	VerbFixtureReplace, VerbFixturePrepare, VerbFixtureReview,
	VerbFixtureAccept,
	VerbRequestTestRetry,
	VerbCardsReconcile,
	VerbBugCorrect,
	VerbLocalReviewAdopt, VerbLocalReviewApprove, VerbMerge,
	VerbLocalReview, VerbLocalReviewStatus, VerbLocalReviewCheck, VerbLocalReviewStop,
	VerbManualPolicyRefresh,
	VerbPing, VerbPost, VerbStatus, VerbAsk, VerbAskWait, VerbRed, VerbGate,
	VerbComment, VerbSubtask, VerbPR, VerbManual, VerbRework, VerbRuns, VerbCancel, VerbResume, VerbFinish, VerbFix,
	VerbTestAnswer, VerbTestBug, VerbRequestAnswer, VerbRequestTest, VerbRequestIssue, VerbRequestIssues, VerbRequestReopen, VerbIssue, VerbStart, VerbPriority, VerbRelate, VerbIssueNew, VerbProjectPriority, VerbRestart,
	VerbInbox, VerbFault, VerbTell, VerbHostWait, VerbChannelHistory, VerbPRTest, VerbTestStop, VerbPRReview, VerbPRReviewStatus, VerbPostDeploy, VerbPostDeployDone,
	VerbWhatsAppGroup, VerbSwitchHarness, VerbStackBase, VerbAside, VerbAsideEnd,
}

// response codes; the CLI uses them as exit codes.
const (
	CodeOK      = 0
	CodeError   = 1
	CodePending = 75
	// CodePaused refuses a step of a run that the resource watch paused.
	CodePaused = 76
)

type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Request carries the arguments of every verb; each verb reads only its own fields.
type Request struct {
	Authorization string `json:"authorization,omitempty"`
	AllowDowngrade bool `json:"allow_downgrade,omitempty"`
	Reason string `json:"reason,omitempty"`
	Generation string `json:"generation,omitempty"`
	Receipt string `json:"receipt,omitempty"`
	Review string `json:"review,omitempty"`
	Verdict string `json:"verdict,omitempty"`
	Before string `json:"before,omitempty"`
	QAAudit string `json:"qa_audit,omitempty"`
	ReviewerAudit string `json:"reviewer_audit,omitempty"`
	Verb    string   `json:"verb"`
	Key     string   `json:"key,omitempty"`
	Text    string   `json:"text,omitempty"`
	Phase   string   `json:"phase,omitempty"`
	ID      int64    `json:"id,omitempty"`
	Repo    string   `json:"repo,omitempty"`
	SHA     string   `json:"sha,omitempty"`
	File    string   `json:"file,omitempty"`
	ExitCode *int `json:"exit_code,omitempty"`
	URL     string   `json:"url,omitempty"`
	Body    string   `json:"body,omitempty"`
	Options []Option `json:"options,omitempty"`
	// After are the issue keys that block a new issue, or the other issue of relate; More keeps its request open for another issue.
	After []string `json:"after,omitempty"`
	More  bool     `json:"more,omitempty"`
	// Project is the registered project of issue-new; Related are the issues the new issue relates to.
	Project string   `json:"project,omitempty"`
	Related []string `json:"related,omitempty"`
	// Say is the short answer that request-issue and test-bug post, and speak for a voice message.
	Say string `json:"say,omitempty"`
	// Session is the Claude Code session that waits for the inbox lines.
	Session string `json:"session,omitempty"`
	Limit int `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	ThreadTS string `json:"thread_ts,omitempty"`
	To       string `json:"to,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Auto     bool   `json:"auto,omitempty"`
	Trigger  string `json:"trigger,omitempty"`
	// For is how long aside sets a run aside, a Go duration; empty waits for the owner's reply.
	For string `json:"for,omitempty"`
}

type Response struct {
	Code   int    `json:"code"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}
