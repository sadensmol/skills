package domain

// IntakeState says how far intake got with one owner message.
type IntakeState string

const (
	// IntakeClaimed: the message is taken, no issue is recorded yet.
	IntakeClaimed IntakeState = "claimed"
	// IntakeDeciding: the control room decides what the message asks: an answer, a test or an issue. Every owner reply
	// in the thread goes to the control room too.
	IntakeDeciding IntakeState = "deciding"
	// IntakeAnswered: the control room answered the message or asked its question, and no reply waits; a later owner
	// reply in the thread goes to the control room again. A restart does not hand it over again.
	IntakeAnswered IntakeState = "answered"
	// IntakeIssued: the issue exists and is recorded; the run and card are still to do. In a test thread the issue
	// collects the bugs until the owner replies fix.
	IntakeIssued IntakeState = "issued"
	// IntakeTesting: the message is a test command whose test started; no bug issue exists yet.
	IntakeTesting IntakeState = "testing"
	// IntakeRefused: a repo has no usable profile; nothing more happens for this message.
	IntakeRefused IntakeState = "refused"
	// IntakeFailed: a step failed and the owner was told, such as one after the issue or the hearing of a Telegram voice
	// note; nothing more happens.
	IntakeFailed IntakeState = "failed"
	// IntakeDone: the run is stored and its card is posted.
	IntakeDone IntakeState = "done"
)

// WaitsForControlRoom reports whether an owner reply in the thread goes to the control room: the message is decided
// there, or was answered there.
func (s IntakeState) WaitsForControlRoom() bool {
	return s == IntakeDeciding || s == IntakeAnswered
}

// Terminal reports whether a redelivery of the message must do nothing.
func (s IntakeState) Terminal() bool {
	return s == IntakeRefused || s == IntakeFailed || s == IntakeDone
}

// IntakeIssue is the Linear issue that intake created for a message.
type IntakeIssue struct {
	ID    string
	Key   string
	Title string
	URL   string
}

// IntakeRequest is the durable record of one owner message.
type IntakeRequest struct {
	ChannelID string
	RequestTS string
	State     IntakeState
	Issue     IntakeIssue
	// TestRepo, when set, makes the message a test command of this repo: its thread collects bugs in Issue.
	TestRepo string
	ReplyThreadTS string
	ReplyID int64
	ReplyAcknowledged bool
	ReplyAnswer string
	ReplyCardTS string
	ReplyCardText string
	FixRequested FixAuthorization
}

type FixAuthorization int

const (
	FixNone FixAuthorization = iota
	FixAutomatic
	FixExplicit
)

// CollectsBugs reports whether an owner reply in the thread is a test reply: the message is a test command and no run
// fixes its bugs yet. A command that found the device busy counts too: the owner may test the app that runs already.
func (r IntakeRequest) CollectsBugs() bool {
	if r.TestRepo == "" {
		return false
	}
	return !r.State.Terminal() || (r.State == IntakeRefused && r.Issue.Key == "")
}
