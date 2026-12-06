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
	VerbGate    = "gate"
	VerbComment = "comment"
	// VerbSubtask creates a child issue under the issue of a run.
	VerbSubtask = "subtask"
	VerbPR      = "pr"
	VerbManual  = "manual"
	VerbRework  = "rework"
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
	VerbRequestIssue  = "request-issue"
	// VerbStart starts a run on an existing issue from the control room, with no owner message.
	VerbStart = "start"
	// VerbPriority sets the Linear priority of a run's issue; the QA lane goes to the highest priority first.
	VerbPriority = "priority"
	// VerbOpenIssues lists the open issues of the project of a request or test reply; VerbRequestDuplicate and
	// VerbTestDuplicate add the message to the open issue it repeats.
	VerbOpenIssues       = "open-issues"
	VerbRequestDuplicate = "request-duplicate"
	VerbTestDuplicate    = "test-duplicate"
	// VerbRestart waits until no red proof or gate runs, then makes serve exit, so the supervisor starts it again.
	VerbRestart = "restart"
)

// Verbs lists every verb the service knows; a verb without a handler answers "not implemented yet".
var Verbs = []string{
	VerbPing, VerbPost, VerbStatus, VerbAsk, VerbAskWait, VerbRed, VerbGate,
	VerbComment, VerbSubtask, VerbPR, VerbManual, VerbRework, VerbRuns, VerbCancel, VerbResume, VerbFinish, VerbFix,
	VerbTestAnswer, VerbTestBug, VerbRequestAnswer, VerbRequestTest, VerbRequestIssue, VerbStart, VerbPriority, VerbRestart,
	VerbOpenIssues, VerbRequestDuplicate, VerbTestDuplicate,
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
	Verb    string   `json:"verb"`
	Key     string   `json:"key,omitempty"`
	Text    string   `json:"text,omitempty"`
	Phase   string   `json:"phase,omitempty"`
	ID      int64    `json:"id,omitempty"`
	Repo    string   `json:"repo,omitempty"`
	SHA     string   `json:"sha,omitempty"`
	URL     string   `json:"url,omitempty"`
	Body    string   `json:"body,omitempty"`
	Options []Option `json:"options,omitempty"`
}

type Response struct {
	Code   int    `json:"code"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}
