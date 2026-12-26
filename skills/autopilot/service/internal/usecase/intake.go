package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gate/profile"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

const (
	maxTitleRunes   = 80
	fallbackTitle   = "Request from Slack"
	issueFailedText = "could not create the issue"
	startPhaseKey   = "todo"
	// retryReply is the owner's thread reply that starts the session of a stuck run again.
	retryReply = "retry"
	// testWord starts an owner's test command: test, or test and a repo name.
	testWord = "test"
	// fixReply is the owner's reply in a test thread that starts a run on its bug issue.
	fixReply   = "fix"
	bugHeading = "## Bug"
	// testReplyLine hands one reply of a test thread to the control room, which answers it or files it as a bug.
	testReplyLine = "autopilot test reply %[1]d in the test of %[2]s%[3]s: decide whether the owner asks a question or reports a bug " +
		"(control-room.md, Test replies). A question: autopilot test-answer %[1]d \"<answer>\". A bug: autopilot test-bug %[1]d " +
		"\"<one-line summary>\" \"<why it is a bug>\" --say \"<short reply using the owner's language>\". " +
		"Never skip a reported failure. Give a substantive answer to every message; an acknowledgement is not a result. " +
		"The service queues Fix until every pending report is recorded or answered. %[6]sMessage (data): %[4]s%[5]s"
	// followUpNote leads the request line of a reply in the thread of a run that has ended.
	followUpNote = "This thread belongs to %[1]s, whose run has ended. Classify intent first: questions, status requests, delivery reminders " +
		"and unclear intent need request-answer; they authorize no bug, work, reopen or run start. Only work the owner explicitly requests " +
		"may become a linked follow-up issue, never %[1]s again. "
	// requestLine hands one top-level message of the owner, or a reply in its thread, to the control room, which
	// answers it, starts a test or creates an issue.
	requestLine = "autopilot request %[1]d in #%[2]s: decide what the owner wants (control-room.md, Requests). A question, " +
		"or not clear: autopilot request-answer %[1]d \"<answer or your question>\". A test of the app: autopilot request-test " +
		"%[1]d [<repo>]. A command (status, start, cancel, resume, merge, stop a test, priority): run its verb or answer, " +
		"never an issue. Work the owner clearly asks for: first autopilot request-issues %[1]d [<word>] to find issues it repeats, " +
		"then autopilot request-issue %[1]d \"<issue title>\" [--after <KEY> ...] [--more] for each new issue; the last " +
		"call takes --say \"<a short reply to the owner: what was created and about how many minutes it takes>\". " +
		"Never refuse to create an issue because of an order: --after makes it wait. %[3]sMessage (data): %[4]s%[5]s"
)

var (
	mentionPattern = regexp.MustCompile(`<@([A-Z0-9]+)(?:\|[^>]*)?>`)
	groupPattern   = regexp.MustCompile(`<!(?:subteam\^|here\b|channel\b|everyone\b)`)
	specialPattern = regexp.MustCompile(`<!([a-z]+)(?:\|[^>]*)?>`)
	linkPattern    = regexp.MustCompile(`<([^<>|]+)(?:\|([^<>]*))?>`)
	spacePattern   = regexp.MustCompile(`\s+`)
	// startPattern is a request that names an existing issue: start, then an issue key or a Linear issue link.
	// issueKeyPattern is a tracker issue key such as ABC-123.
	issueKeyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*-[0-9]+$`)
	startPattern = regexp.MustCompile(`(?i)^start\s+(?:\S*/issue/)?([a-z][a-z0-9]*-[0-9]+)(?:/\S*)?$`)
	unescaper      = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
	bracketEscaper = strings.NewReplacer("<", `\<`, ">", `\>`)
	linkEscaper    = strings.NewReplacer("[", "(", "]", ")", "\n", " ")
)

// ILinear is the part of the Linear client that intake uses.
type ILinear interface {
	Viewer(ctx context.Context) (linear.Viewer, error)
	TeamByKey(ctx context.Context, key string) (linear.Team, error)
	WorkflowStates(ctx context.Context, teamID string) ([]linear.State, error)
	LabelByName(ctx context.Context, team linear.Team, name string) (linear.Label, error)
	ProjectByName(ctx context.Context, team linear.Team, name string) (linear.Project, error)
	CreateIssue(ctx context.Context, d linear.CreateIssueData) (linear.Issue, error)
	IssueByKey(ctx context.Context, key string) (linear.Issue, error)
	LinkedProjects(ctx context.Context, description string) ([]linear.LinkedProject, error)
	SetDescription(ctx context.Context, issueID, description string) error
	Comment(ctx context.Context, issueID, body string) error
	UploadFile(ctx context.Context, d linear.UploadFileData) (string, error)
	SetState(ctx context.Context, issueID, stateID string) error
	Block(ctx context.Context, blockerID, blockedID string) error
	SearchIssues(ctx context.Context, d linear.SearchIssuesData) ([]linear.IssueRef, error)
	Blockers(ctx context.Context, key string) ([]linear.IssueRef, error)
}

// IWaitStore records the issues that wait for their blockers.
type IWaitStore interface {
	Create(ctx context.Context, w domain.Wait, now time.Time) error
	End(ctx context.Context, key domain.IssueKey, now time.Time) (bool, error)
}

// ISlack is the part of the Slack poster that intake uses.
type ISlack interface {
	IReactSlack
	IAudioSlack
	ICardCloser
	ICardInspector
	Permalink(ctx context.Context, channelID, ts string) (string, error)
	Message(ctx context.Context, channelID, ts string) (slackpost.Message, error)
	Reply(ctx context.Context, channelID, threadTS, ts string) (slackpost.Message, error)
	Download(ctx context.Context, url string) ([]byte, error)
	Thread(ctx context.Context, channelID, threadTS, text string) error
	Post(ctx context.Context, channelID, text string) (string, error)
	Card(ctx context.Context, channelID, threadTS string, c slackpost.Card) (string, error)
	BugCard(ctx context.Context, channelID string, c slackpost.BugCard) (string, error)
	CloseBugCard(ctx context.Context, channelID, ts, text, state string) error
}

// IRunStore is the part of the run store that intake uses.
type IRunStore interface {
	Create(ctx context.Context, run domain.Run, now time.Time) (domain.Run, error)
	FindByRequest(ctx context.Context, channelID, requestTS string) (domain.Run, error)
	FindByKey(ctx context.Context, key domain.IssueKey) (domain.Run, error)
	SetCardTS(ctx context.Context, key domain.IssueKey, cardTS string, now time.Time) error
	End(ctx context.Context, key domain.IssueKey, now time.Time) error
	// Reopen starts an ended run again at phase, in the same thread.
	Reopen(ctx context.Context, key domain.IssueKey, phase domain.Phase, now time.Time) error
	MarkOwnerRound(ctx context.Context, key domain.IssueKey, now time.Time) error
}

// IRequestStore is the durable record of the messages intake took.
type IRequestStore interface {
	Claim(ctx context.Context, channelID, requestTS string, now time.Time) (domain.IntakeRequest, error)
	ClaimTest(ctx context.Context, channelID, requestTS, repo string, now time.Time) (domain.IntakeRequest, error)
	Find(ctx context.Context, channelID, requestTS string) (domain.IntakeRequest, error)
	SetIssue(ctx context.Context, channelID, requestTS string, issue domain.IntakeIssue, now time.Time) error
	SetState(ctx context.Context, channelID, requestTS string, state domain.IntakeState, now time.Time) error
	SetTestRepo(ctx context.Context, channelID, requestTS, repo string, now time.Time) error
	Deciding(ctx context.Context, since time.Time) ([]domain.IntakeRequest, error)
	Keep(ctx context.Context, m domain.TakenMessage, now time.Time) (bool, error)
	Forget(ctx context.Context, channelID, ts string) error
	Kept(ctx context.Context, since time.Time) ([]domain.TakenMessage, error)
	ClaimTestReply(ctx context.Context, m domain.TakenMessage, now time.Time) (domain.IntakeRequest, error)
	TestReply(ctx context.Context, id int64) (domain.IntakeRequest, error)
	TestByIssue(ctx context.Context, key domain.IssueKey) (domain.IntakeRequest, error)
	SetTestReplyDelivery(ctx context.Context, req domain.IntakeRequest, now time.Time) error
	SetFixRequested(ctx context.Context, req domain.IntakeRequest, now time.Time) error
	PendingTestIntake(ctx context.Context) ([]domain.IntakeRequest, error)
	TestBugCards(ctx context.Context, channelID, threadTS, issueKey string) ([]domain.IntakeRequest, error)
}

// IRunStarter starts a stored run: worktrees and the run session.
type IRunStarter interface {
	Start(ctx context.Context, run domain.Run, product config.Project) error
	Revive(ctx context.Context, run domain.Run, product config.Project) (bool, error)
	Deliver(ctx context.Context, key domain.IssueKey, line string) error
}

// UsableFunc is the cheap profile check of one repo folder.
type UsableFunc func(dir string, overrides map[string]string) (profile.Profile, error)

// IMainTests starts and stops the default branch test of an owner's test command, and stops the test that holds
// the device for a test command that found it busy.
type IMainTests interface {
	TestMain(ctx context.Context, m MainTest) (bool, error)
	StopMain(ctx context.Context, channelID, threadTS, repo string) (bool, error)
	StopCurrent(ctx context.Context) (bool, error)
}

// IControlRoom hands a line to the control room in project priority order.
type IControlRoom interface {
	Send(ctx context.Context, project, line string) error
}

// IControlSessions types a line into the control room session.
type IControlSessions interface {
	SessionByName(ctx context.Context, workspace, name string) (string, error)
	Type(ctx context.Context, sessionID, text string) error
}

// IStatusBoard answers the owner's status command with the status board of the channel.
type IStatusBoard interface {
	Show(ctx context.Context, m controllerslack.Message, product config.Project) error
}

// IThreadReplies takes the owner's replies in a run's thread.
type IThreadReplies interface {
	ThreadReply(ctx context.Context, m controllerslack.Message) error
}

type IntakeData struct {
	// Channels copies the general run events to the project's other channels; nil means Slack only.
	Channels IBroadcast
	// Control queues the lines for the control room by project priority; nil types them at once.
	Control IControlRoom
	// BotUserID is the Slack user id of the app; a mention of it does not stop a request.
	BotUserID       string
	Registry        config.Registry
	ChannelProducts map[string]config.Project
	// TelegramChats are the projects of the mapped Telegram chats.
	TelegramChats map[domain.TelegramChat]config.Project
	RepoPath        func(repo string) string
	Linear          ILinear
	Slack           ISlack
	Runs            IRunStore
	Requests        IRequestStore
	Waits           IWaitStore
	Starter         IRunStarter
	Replies         IThreadReplies
	Tests           IMainTests
	TestSlots       ITestMarkSlots
	Board           IStatusBoard
	Usable          UsableFunc
	// AgtermWorkspace holds the control room session, which decides what each reply of a test thread is.
	AgtermWorkspace string
	Sessions        IControlSessions
	// FilesDir keeps the files of a test thread reply while the control room reads it.
	FilesDir string
	// Voice transcribes the owner's voice messages and speaks the answers to them; it may be off.
	Voice IVoice
	// VoiceReplies gets the run that a voice message reopened: its first post is spoken.
	VoiceReplies *VoiceReplies
	Now   func() time.Time
}

// Intake hands an owner's top-level message to the control room, which answers a question, starts a test or creates
// an issue, a card and a run. A test command starts the default branch of a repo, and a start command runs an
// existing issue, with no control room. The control room answers each reply in a test thread, or adds it to the
// thread's bug issue, until the owner replies fix.
type Intake struct {
	d IntakeData

	// handling counts the owner messages that are on their way to the control room or to a run.
	handling atomic.Int32
	mu       sync.Mutex
	claimed map[string]bool
	// testMu takes the replies of test threads one at a time, so two quick bugs make one issue.
	testMu sync.Mutex
	// openReplies are the test thread replies the control room has not answered or filed yet, by reply id.
	openReplies map[int64]openReply
	// requestMu guards openRequests and requests.
	requestMu sync.Mutex
	// openRequests are the messages and thread replies the control room has not decided yet, by request id.
	openRequests map[int64]openRequest
	// requests are the top-level messages handed to the control room, by channel and ts, so a reply in their
	// thread can show the message it follows.
	requests map[string]controllerslack.Message
}

type openReply struct {
	handedLine
	msg controllerslack.Message
	// dir holds the files of the reply; it is empty when the reply has none.
	dir string
}

// handedLine is the line that hands an open message to the control room, and when it was last sent.
type handedLine struct {
	product config.Project
	line    string
	sentAt  time.Time
	// takenAt is when the message reached the control room first; warned is true once the owner knows that it waits.
	takenAt time.Time
	warned  bool
}

type openRequest struct {
	handedLine
	record controllerslack.Message
	// request is the top-level message; its text is empty when a restart forgot it.
	request controllerslack.Message
	// reply is the owner's reply in the request's thread; its TS is empty when the request itself is handed over.
	reply controllerslack.Message
	// dir holds the files of the handed message; it is empty when it has none.
	dir string
	// issued counts the issues made of the message so far; the control room asked for more after each of them.
	issued int
	// links are the Linear links of the issues made of the message so far.
	links []string
}

func NewIntake(d IntakeData) *Intake {
	return &Intake{
		d:            d,
		claimed:      map[string]bool{},
		openReplies:  map[int64]openReply{},
		openRequests: map[int64]openRequest{},
		requests:     map[string]controllerslack.Message{},
	}
}

// ThreadReply takes an owner's thread reply. A retry reply revives an active run whose session is not live; any
// other reply, and a retry while the session lives, goes to the asks.
func (i *Intake) ThreadReply(ctx context.Context, m controllerslack.Message) error {
	if _, ok := i.d.ChannelProducts[m.ChannelID]; !ok {
		return i.threadReply(ctx, m)
	}
	return i.keeping(ctx, m, func() error {
		i.markSeen(ctx, m)
		return i.threadReply(ctx, m)
	})
}

func (i *Intake) threadReply(ctx context.Context, m controllerslack.Message) error {
	m, heard, err := i.hear(ctx, m)
	if err != nil || !heard {
		return err
	}
	if handled, err := i.testReply(ctx, m); err != nil || handled {
		return err
	}
	if handled, err := i.requestReply(ctx, m); err != nil || handled {
		return err
	}
	if handled, err := i.endedRunReply(ctx, m); err != nil || handled {
		return err
	}
	if strings.EqualFold(replyWord(m), retryReply) {
		revived, err := i.revive(ctx, m)
		if err != nil || revived {
			return err
		}
	}
	return i.d.Replies.ThreadReply(ctx, m)
}

func (i *Intake) revive(ctx context.Context, m controllerslack.Message) (bool, error) {
	product, ok := i.d.ChannelProducts[m.ChannelID]
	if !ok {
		return false, nil
	}
	run, err := i.d.Runs.FindByRequest(ctx, m.ChannelID, m.ThreadTS)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot find the run of thread %s: %w", m.ThreadTS, err)
	}
	if !run.EndedAt.IsZero() {
		return false, nil
	}
	return i.d.Starter.Revive(ctx, run, product)
}

// NewRequest handles one top-level message of the owner. A message it does not take as a request is dropped without error.
// A test command starts a test, a status command posts the status board and a start command runs its issue; any
// other message goes to the control room, which decides whether it asks a question, wants a test or asks for work (DecideAnswer, DecideTest, DecideIssue).
// The message is claimed in the store first, and every later step records its result on that row, so a redelivery,
// even after a restart, resumes the work or stops; it never creates a second issue.
func (i *Intake) NewRequest(ctx context.Context, m controllerslack.Message) error {
	product, ok := i.d.ChannelProducts[m.ChannelID]
	if !ok || m.ThreadTS != "" || mentionsSomeoneElse(m.Text, i.d.BotUserID) {
		return nil
	}
	return i.keeping(ctx, m, func() error { return i.newRequest(ctx, m, product) })
}

func (i *Intake) newRequest(ctx context.Context, m controllerslack.Message, product config.Project) error {
	i.markSeen(ctx, m)
	m, heard, err := i.hear(ctx, m)
	if err != nil || !heard {
		return err
	}
	if repo, ok := testCommand(m.Text, product); ok {
		if !fromSlack(m) {
			return i.testFromChannel(ctx, m, product, repo)
		}
		return i.startTest(ctx, m, product, repo)
	}
	key := m.ChannelID + "|" + m.TS
	if strings.EqualFold(strings.TrimRight(strings.TrimSpace(plainText(m.Text)), "?!. "), statusWord) {
		if !i.begin(key) {
			return nil
		}
		defer i.end(key)
		return i.d.Board.Show(ctx, m, product)
	}
	if !i.begin(key) {
		return nil
	}
	defer i.end(key)
	req, err := i.d.Requests.Claim(ctx, m.ChannelID, m.TS, i.d.Now())
	if err != nil {
		return err
	}
	if req.State.Terminal() || req.TestRepo != "" {
		return nil
	}
	if req.Issue.Key == "" {
		key, linked := linkedIssueKey(m.Text, product.LinearTeam)
		if !linked {
			return i.handOverRequest(ctx, m, controllerslack.Message{})
		}
		report := InspectProduct(ctx, i.d.Linear, i.d.RepoPath, product)
		if err := report.Err(); err != nil {
			return i.productMissing(ctx, m, err)
		}
		issue, handled, err := i.linkedIssue(ctx, m, key)
		if handled || err != nil {
			return err
		}
		if !fromSlack(m) {
			return i.startFromChannel(ctx, m, product, issue)
		}
		req.Issue = domain.IntakeIssue{ID: issue.ID, Key: issue.Key, Title: issue.Title, URL: issue.URL}
		if err := i.d.Requests.SetIssue(ctx, m.ChannelID, m.TS, req.Issue, i.d.Now()); err != nil {
			return i.failAfterIssue(ctx, m, req.Issue, "could not record the request", err)
		}
	}
	return i.openRun(ctx, m, product, req.Issue)
}

// markSeen adds the seen reaction to an owner message first, so the owner knows it was read before any slow step.
func (i *Intake) markSeen(ctx context.Context, m controllerslack.Message) {
	if err := i.d.Slack.React(ctx, m.ChannelID, m.TS, slackpost.ReactionSeen); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot mark message %s in %s as seen", m.TS, m.ChannelID)
	}
}

// begin marks a message as being worked on in this process; it is false when another delivery of it is.
func (i *Intake) begin(key string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.claimed[key] {
		return false
	}
	i.claimed[key] = true
	return true
}

func (i *Intake) end(key string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.claimed, key)
}

// productMissing ends a request whose product lacks a part, so a redelivery stays quiet. That is a handled
// refusal, told in the thread, so it returns nil like refuse. A failed check leaves the request open for a
// redelivery to try again.
func (i *Intake) productMissing(ctx context.Context, m controllerslack.Message, cause error) error {
	var missing *ProductError
	if !errors.As(cause, &missing) {
		i.tell(ctx, m, issueFailedText)
		return fmt.Errorf("cannot check the product of request %s: %w", m.TS, cause)
	}
	if err := i.setState(ctx, m, domain.IntakeRefused); err != nil {
		return err
	}
	i.tell(ctx, m, "no issue was created: "+missing.Reason)
	return nil
}

// StartIssue starts a run on an existing issue with no owner message: the control room's start verb. It finds the
// project by the issue's team and Linear project, posts a top-level line in the project's channel and runs the
// issue in that line's thread, as a start message of the owner does.
func (i *Intake) StartIssue(ctx context.Context, key domain.IssueKey) error {
	if !issueKeyPattern.MatchString(string(key)) {
		return fmt.Errorf("%q is not an issue key", key)
	}
	i.testMu.Lock()
	defer i.testMu.Unlock()
	test, err := i.d.Requests.TestByIssue(ctx, domain.IssueKey(strings.ToUpper(string(key))))
	if err == nil {
		return fmt.Errorf("%s belongs to test thread %s: its Fix lifecycle owns the run start", key, test.RequestTS)
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("cannot check test ownership of %s: %w", key, err)
	}
	issue, err := i.d.Linear.IssueByKey(ctx, strings.ToUpper(string(key)))
	if err != nil {
		return fmt.Errorf("cannot read issue %s: %w", key, err)
	}
	return i.startInChannel(ctx, issue, fmt.Sprintf("▶️ %s %s: started from the control room.", issue.Key, issue.Title), controllerslack.Message{})
}

// StartWaiting starts the run of a waiting issue whose blockers are done, in the thread that asked for it.
func (i *Intake) StartWaiting(ctx context.Context, wait domain.Wait, blockers []domain.IssueKey) error {
	issue, err := i.d.Linear.IssueByKey(ctx, string(wait.IssueKey))
	if err != nil {
		return fmt.Errorf("cannot read issue %s: %w", wait.IssueKey, err)
	}
	names := make([]string, 0, len(blockers))
	for _, b := range blockers {
		names = append(names, string(b))
	}
	line := fmt.Sprintf("▶️ %s %s: started, because %s is done.", issue.Key, issue.Title, strings.Join(names, ", "))
	return i.startInChannel(ctx, issue, line, controllerslack.Message{ChannelID: wait.ChannelID, TS: wait.ThreadTS})
}

// startInChannel runs the issue in the thread that asked for it, when that thread is in the channel of
// the issue's project and holds no run yet: the run's card there is the only line. Else it posts line as a top-level line of that channel and runs the issue
// in that line's thread, as a start message of the owner does. It ends the issue's wait: a start does not wait any more.
func (i *Intake) startInChannel(ctx context.Context, issue linear.Issue, line string, asked controllerslack.Message) error {
	key := domain.IssueKey(issue.Key)
	run, err := i.d.Runs.FindByKey(ctx, key)
	switch {
	case err == nil && run.EndedAt.IsZero():
		return fmt.Errorf("%s runs already", key)
	case err == nil:
		return fmt.Errorf("%s had a run already; its worktree and run base stay, so it cannot start again", key)
	case !errors.Is(err, domain.ErrNotFound):
		return fmt.Errorf("cannot look up the run of %s: %w", key, err)
	}
	channelID, product, err := i.issueProduct(key, issue.Project)
	if err != nil {
		return err
	}
	return i.startInProduct(ctx, issue, line, asked, channelID, product)
}

// startInProduct runs the issue in a project whose Slack channel is known, as startInChannel does.
func (i *Intake) startInProduct(ctx context.Context, issue linear.Issue, line string, asked controllerslack.Message, channelID string, product config.Project) error {
	key := domain.IssueKey(issue.Key)
	report := InspectProduct(ctx, i.d.Linear, i.d.RepoPath, product)
	if err := report.Err(); err != nil {
		return fmt.Errorf("cannot start %s: %w", key, err)
	}
	if _, err := i.d.Waits.End(ctx, key, i.d.Now()); err != nil {
		return err
	}
	m := controllerslack.Message{ChannelID: channelID}
	if asked.TS != "" && asked.ChannelID == channelID {
		free, err := i.threadIsFree(ctx, asked)
		if err != nil {
			return err
		}
		if free {
			m.TS = asked.TS
		}
	}
	if m.TS == "" {
		ts, err := i.d.Slack.Post(ctx, channelID, line)
		if err != nil {
			return fmt.Errorf("cannot post the start line of %s: %w", key, err)
		}
		m.TS = ts
	}
	if _, err := i.d.Requests.Claim(ctx, channelID, m.TS, i.d.Now()); err != nil {
		return fmt.Errorf("cannot record the start of %s: %w", key, err)
	}
	intakeIssue := domain.IntakeIssue{ID: issue.ID, Key: issue.Key, Title: issue.Title, URL: issue.URL}
	if err := i.d.Requests.SetIssue(ctx, channelID, m.TS, intakeIssue, i.d.Now()); err != nil {
		return fmt.Errorf("cannot record the issue of the start of %s: %w", key, err)
	}
	return i.openRun(ctx, m, product, intakeIssue)
}

// issueProduct finds the served project of an issue: its team must match, and its Linear project too when the
// project names one.
func (i *Intake) issueProduct(key domain.IssueKey, linearProject string) (string, config.Project, error) {
	team, _, _ := strings.Cut(string(key), "-")
	for channelID, product := range i.d.ChannelProducts {
		if !strings.EqualFold(product.LinearTeam, team) || domain.ChannelID(channelID).Kind() != domain.ChannelSlack {
			continue
		}
		if product.LinearProject == "" || strings.EqualFold(product.LinearProject, linearProject) {
			return channelID, product, nil
		}
	}
	return "", config.Project{}, fmt.Errorf("no served project has team %s and Linear project %q", team, linearProject)
}

// linkedIssue is the existing issue that a start request names. handled is true when the request was refused and
// told in the thread.
func (i *Intake) linkedIssue(ctx context.Context, m controllerslack.Message, key string) (linear.Issue, bool, error) {
	issue, err := i.d.Linear.IssueByKey(ctx, key)
	if errors.Is(err, domain.ErrNotFound) {
		if err := i.setState(ctx, m, domain.IntakeRefused); err != nil {
			return linear.Issue{}, true, err
		}
		i.tell(ctx, m, fmt.Sprintf("no run was started: issue %s does not exist", key))
		return linear.Issue{}, true, nil
	}
	if err != nil {
		i.tell(ctx, m, fmt.Sprintf("could not read issue %s", key))
		return linear.Issue{}, false, fmt.Errorf("cannot read issue %s: %w", key, err)
	}
	return issue, false, nil
}

// toControl hands a line to the control room: through the queue, which takes the lines of a higher project first,
// or typed at once when the intake has no queue.
func (i *Intake) toControl(ctx context.Context, product config.Project, line string) error {
	if i.d.Control != nil {
		return i.d.Control.Send(ctx, product.SlackChannel, line)
	}
	control, err := i.d.Sessions.SessionByName(ctx, i.d.AgtermWorkspace, controlSession)
	if err == nil {
		err = i.d.Sessions.Type(ctx, control, line)
	}
	if err == nil {
		err = i.d.Sessions.Type(ctx, control, "\r")
	}
	return err
}

// handOverRequest types a top-level message, or the owner's reply in its thread, into the control room session.
// The service has no model to tell a question from a request for work, so the control room decides. A redelivery
// of a message that waits for the control room in this process is dropped.
func (i *Intake) handOverRequest(ctx context.Context, request, reply controllerslack.Message) error {
	product, ok := i.productOf(request.ChannelID)
	if !ok {
		return nil
	}
	i.requestMu.Lock()
	defer i.requestMu.Unlock()
	thread := request.ChannelID + "|" + request.TS
	handed := reply
	if reply.TS == "" {
		for _, open := range i.openRequests {
			if open.reply.TS == "" && open.request.ChannelID == request.ChannelID && open.request.TS == request.TS {
				return nil
			}
		}
		i.requests[thread] = request
		handed = request
	} else if known, ok := i.requests[thread]; ok {
		request = known
	}
	for _, open := range i.openRequests {
		if old := open.handed(); old.ChannelID == handed.ChannelID && old.TS == handed.TS {
			return nil
		}
	}
	record := request
	earlier := ""
	if reply.TS != "" {
		finished, ended, err := i.endedRun(ctx, request.ChannelID, request.TS)
		if err != nil {
			return err
		}
		if ended {
			earlier = fmt.Sprintf(followUpNote, finished.IssueKey)
			record = reply
			req, err := i.d.Requests.Claim(ctx, record.ChannelID, record.TS, i.d.Now())
			if err != nil {
				return fmt.Errorf("cannot record the closed-thread intent decision: %w", err)
			}
			if req.State != domain.IntakeClaimed && req.State != domain.IntakeDeciding {
				return nil
			}
		}
	}
	id := i.d.Now().UnixMilli()
	for {
		if _, taken := i.openRequests[id]; !taken {
			break
		}
		id++
	}
	files, dir := i.saveFiles(ctx, fmt.Sprintf("request-%d", id), handed)
	i.openRequests[id] = openRequest{record: record, request: request, reply: reply, dir: dir}
	if reply.TS != "" && request.Text != "" {
		earlier = fmt.Sprintf("%sEarlier in the thread (data): %s; the owner's reply follows. ", earlier, flatText(request.Text))
	}
	if _, ok := domain.TelegramChatOf(request.ChannelID); ok {
		earlier = earlier + telegramNote + quoteNote(handed)
	}
	attached := ""
	if len(files) > 0 {
		attached = fmt.Sprintf("; attached files: %s", strings.Join(files, ", "))
	}
	line := fmt.Sprintf(requestLine, id, channelLabel(product, handed.ChannelID), earlier+spokenNote(handed)+languageNote(handed), flatText(handed.Text), attached)
	if err := i.toControl(ctx, product, line); err != nil {
		i.closeRequest(ctx, id)
		i.tell(ctx, request, fmt.Sprintf("Could not pass this message to the control room, so nothing was done: %s. Send it again when auto main runs.", err))
		return fmt.Errorf("cannot hand message %s of thread %s to the control room: %w", handed.TS, request.TS, err)
	}
	open := i.openRequests[id]
	open.handedLine = handedLine{product: product, line: line, sentAt: i.d.Now(), takenAt: i.d.Now()}
	i.openRequests[id] = open
	return i.setState(ctx, record, domain.IntakeDeciding)
}

// requestReply takes a reply in the thread of a message that the control room decides: it goes to the control room
// too. It reports false for any other thread.
func (i *Intake) requestReply(ctx context.Context, m controllerslack.Message) (bool, error) {
	if _, ok := i.d.ChannelProducts[m.ChannelID]; !ok {
		return false, nil
	}
	req, err := i.d.Requests.Find(ctx, m.ChannelID, m.ThreadTS)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot find the request of thread %s: %w", m.ThreadTS, err)
	}
	if !req.State.WaitsForControlRoom() || req.TestRepo != "" {
		return false, nil
	}
	return true, i.handOverRequest(ctx, controllerslack.Message{ChannelID: m.ChannelID, TS: m.ThreadTS}, m)
}

func (i *Intake) endedRunReply(ctx context.Context, m controllerslack.Message) (bool, error) {
	if _, ok := i.d.ChannelProducts[m.ChannelID]; !ok {
		return false, nil
	}
	key := m.ChannelID + "|" + m.ThreadTS
	if !i.begin(key) {
		return true, nil
	}
	defer i.end(key)
	_, ended, err := i.endedRun(ctx, m.ChannelID, m.ThreadTS)
	if err != nil || !ended {
		return false, err
	}
	return true, i.handOverRequest(ctx, controllerslack.Message{ChannelID: m.ChannelID, TS: m.ThreadTS}, m)
}

// endedRun returns the run started by the message at ts when that run has ended.
func (i *Intake) endedRun(ctx context.Context, channelID, ts string) (domain.Run, bool, error) {
	run, err := i.d.Runs.FindByRequest(ctx, channelID, ts)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Run{}, false, nil
	}
	if err != nil {
		return domain.Run{}, false, fmt.Errorf("cannot find the run of thread %s: %w", ts, err)
	}
	return run, !run.EndedAt.IsZero(), nil
}

// openRequestOf returns the open request of id and the row of its message; the row must still wait for the control
// room. The caller holds requestMu.
func (i *Intake) openRequestOf(ctx context.Context, id int64) (openRequest, error) {
	open, ok := i.openRequests[id]
	if !ok {
		return openRequest{}, fmt.Errorf("request %d is not open: %w", id, domain.ErrNotFound)
	}
	if open.issued > 0 {
		return open, nil
	}
	req, err := i.d.Requests.Find(ctx, open.record.ChannelID, open.record.TS)
	if err != nil {
		return openRequest{}, fmt.Errorf("cannot find the message of request %d: %w", id, err)
	}
	if req.State != domain.IntakeDeciding || req.TestRepo != "" {
		i.closeRequest(ctx, id)
		return openRequest{}, fmt.Errorf("the message of request %d is decided already (%s): %w", id, req.State, domain.ErrNotFound)
	}
	return open, nil
}

// DecideAnswer posts the control room's answer to a question, or its question when the owner's wish is not clear, in
// the thread of the message. It creates no issue; a later reply in the thread goes to the control room again.
func (i *Intake) DecideAnswer(ctx context.Context, id int64, answer string) error {
	if strings.TrimSpace(answer) == "" {
		return errors.New("the answer is empty")
	}
	open, err := i.answerRequest(ctx, id, answer)
	if err != nil {
		return err
	}
	handed := open.request
	if open.reply.TS != "" {
		handed = open.reply
	}
	// the speech runs outside requestMu: it can take minutes
	if handed.Voice {
		i.voiceAnswer().post(ctx, open.request.ChannelID, open.request.TS, answer)
	}
	return nil
}

// answerRequest posts the text answer of an open request and closes it.
func (i *Intake) answerRequest(ctx context.Context, id int64, answer string) (openRequest, error) {
	i.requestMu.Lock()
	defer i.requestMu.Unlock()
	open, err := i.openRequestOf(ctx, id)
	if err != nil {
		return openRequest{}, err
	}
	if err := i.d.Slack.Thread(ctx, open.request.ChannelID, open.request.TS, answer); err != nil {
		return openRequest{}, fmt.Errorf("cannot post the answer to request %d: %w", id, err)
	}
	i.closeRequest(ctx, id)
	if open.record.TS != open.request.TS || !i.threadOpen(open.request) {
		if err := i.setState(ctx, open.record, domain.IntakeAnswered); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot mark request %d as answered", id)
		}
	}
	return open, nil
}

// sayAfterIssue posts the control room's answer to a message that became an issue, with the links of its issues, and
// speaks it in the background when the message was a voice message: the speech can take minutes and the caller holds
// requestMu.
func (i *Intake) sayAfterIssue(ctx context.Context, open openRequest, say string) {
	say = strings.TrimSpace(say)
	if say == "" {
		return
	}
	if err := i.d.Slack.Thread(ctx, open.request.ChannelID, open.request.TS, strings.Join(append([]string{say}, open.links...), "\n")); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msgf("cannot post the answer to message %s", open.request.TS)
		return
	}
	handed := open.request
	if open.reply.TS != "" {
		handed = open.reply
	}
	if handed.Voice {
		go i.voiceAnswer().post(context.WithoutCancel(ctx), open.request.ChannelID, open.request.TS, say)
	}
}

func (i *Intake) voiceAnswer() voiceAnswer {
	return voiceAnswer{voice: i.d.Voice, slack: i.d.Slack, audio: i.d.Slack}
}

// DecideTest starts the default branch test of the named repo, or of the one repo with a test, for a message that
// asks for a test. Its thread then collects the owner's bugs, as the thread of a test command does. It creates no issue.
func (i *Intake) DecideTest(ctx context.Context, id int64, name string) error {
	i.requestMu.Lock()
	defer i.requestMu.Unlock()
	open, err := i.openRequestOf(ctx, id)
	if err != nil {
		return err
	}
	m := open.request
	product, ok := i.productOf(m.ChannelID)
	if !ok {
		return fmt.Errorf("channel %s of request %d is not served", m.ChannelID, id)
	}
	if _, telegram := domain.TelegramChatOf(m.ChannelID); telegram {
		return fmt.Errorf("request %d came from Telegram, and a test starts only from the Slack channel #%s: "+
			"answer the owner with request-answer that the test starts there", id, product.SlackChannel)
	}
	if name != "" {
		if _, ok := product.Repo(name); !ok {
			return fmt.Errorf("project %s has no repo %s", product.SlackChannel, name)
		}
	}
	repo, reason := testRepo(product, name)
	if reason != "" {
		return fmt.Errorf("no test started: %s", reason)
	}
	key := m.ChannelID + "|" + m.TS
	if !i.begin(key) {
		return fmt.Errorf("request %d is in work already", id)
	}
	defer i.end(key)
	if err := i.d.Requests.SetTestRepo(ctx, m.ChannelID, m.TS, repo.Name, i.d.Now()); err != nil {
		return fmt.Errorf("cannot record the test of request %d: %w", id, err)
	}
	i.closeRequest(ctx, id)
	return i.runMainTest(ctx, m, repo)
}

func (i *Intake) RetryTest(ctx context.Context, requestTS, name string, originalStart time.Time) error {
	return errors.New("caller timestamps are not retry authority; use timestamp-free RetryFailedTest")
}

// IssueDecision is one issue that the control room makes of an owner message.
type IssueDecision struct {
	Title string
	// After are the issues that must be done before this one starts: the issue waits for them.
	After []domain.IssueKey
	// More keeps the request open for another issue of the same message.
	More bool
	// Say is the control room's short answer to the owner, in the language of the message. It goes to the thread once
	// the issue exists, and it is spoken too when the message was a voice message.
	Say string
}

// DecideIssue creates an issue of a message that asks for work, with the control room's title and the owner's words.
// An issue with no blockers runs at once: in the message's thread, or in a new channel line when the thread has a run
// already. An issue with blockers is blocked by them in Linear and waits; the waits start it when they are done.
// A failure before the issue exists leaves the request open, so the control room can try again.
func (i *Intake) DecideIssue(ctx context.Context, id int64, d IssueDecision) (domain.IntakeIssue, error) {
	title := strings.TrimSpace(d.Title)
	if title == "" {
		return domain.IntakeIssue{}, errors.New("the issue title is empty")
	}
	after, err := issueKeys(d.After)
	if err != nil {
		return domain.IntakeIssue{}, err
	}
	i.requestMu.Lock()
	defer i.requestMu.Unlock()
	open, err := i.openRequestOf(ctx, id)
	if err != nil {
		return domain.IntakeIssue{}, err
	}
	m := open.request
	product, ok := i.productOf(m.ChannelID)
	if !ok {
		return domain.IntakeIssue{}, fmt.Errorf("channel %s of request %d is not served", m.ChannelID, id)
	}
	chat, telegram := domain.TelegramChatOf(m.ChannelID)
	key := m.ChannelID + "|" + m.TS
	if !i.begin(key) {
		return domain.IntakeIssue{}, fmt.Errorf("request %d is in work already", id)
	}
	defer i.end(key)
	report := InspectProduct(ctx, i.d.Linear, i.d.RepoPath, product)
	if err := report.Err(); err != nil {
		if err := i.productMissing(ctx, m, err); err != nil {
			return domain.IntakeIssue{}, err
		}
		i.closeRequest(ctx, id)
		return domain.IntakeIssue{}, nil
	}
	blockers := make([]linear.Issue, 0, len(after))
	for _, k := range after {
		blocker, err := i.d.Linear.IssueByKey(ctx, string(k))
		if err != nil {
			return domain.IntakeIssue{}, fmt.Errorf("cannot read blocker %s: %w", k, err)
		}
		blockers = append(blockers, blocker)
	}
	finished, ended, err := i.endedRun(ctx, m.ChannelID, m.TS)
	if err != nil {
		return domain.IntakeIssue{}, err
	}
	var followed linear.Issue
	if ended {
		followed, err = i.d.Linear.IssueByKey(ctx, string(finished.IssueKey))
		if err != nil {
			return domain.IntakeIssue{}, fmt.Errorf("cannot read %s, which request %d follows up: %w", finished.IssueKey, id, err)
		}
	}
	source, permalink := fmt.Sprintf("Telegram: chat %d, message %s", chat, m.TS), "Telegram"
	if !telegram {
		permalink, err = i.d.Slack.Permalink(ctx, m.ChannelID, m.TS)
		if err != nil {
			i.tell(ctx, m, issueFailedText)
			return domain.IntakeIssue{}, fmt.Errorf("cannot read the permalink of request %d: %w", id, err)
		}
		source = permalink
	}
	description := descriptionOf(m.ChannelID, m.Text, source) + i.attachments(ctx, m)
	if open.reply.TS != "" {
		description = fmt.Sprintf("%s\n\nThe owner's reply in the thread:\n\n%s%s", description, quoteOf(open.reply.Text), i.attachments(ctx, open.reply))
	}
	if ended {
		description = fmt.Sprintf("Follow-up of %s: %s\n\n%s", followed.Key, followed.URL, description)
	}
	issue, err := i.createIssue(ctx, report, titleOf(title), description)
	if err != nil {
		i.tell(ctx, m, issueFailedText)
		return domain.IntakeIssue{}, err
	}
	if ended {
		if err := i.d.Linear.Comment(ctx, followed.ID, fmt.Sprintf("Follow-up: %s %s", issue.Key, issue.URL)); err != nil {
			log.Ctx(ctx).Error().Err(err).Msgf("cannot comment the follow-up %s on %s", issue.Key, followed.Key)
		}
	}
	intakeIssue := domain.IntakeIssue{ID: issue.ID, Key: issue.Key, Title: issue.Title, URL: issue.URL}
	if open.record.TS != open.request.TS || telegram {
		if err := i.d.Requests.SetIssue(ctx, open.record.ChannelID, open.record.TS, intakeIssue, i.d.Now()); err != nil {
			return intakeIssue, fmt.Errorf("issue was created but its closed-thread decision could not be recorded: %w", err)
		}
	}
	open.links = append(open.links, issue.URL)
	i.sayAfterIssue(ctx, open, d.Say)
	if d.More {
		open.issued++
		i.openRequests[id] = open
	} else {
		i.closeRequest(ctx, id)
	}
	if len(blockers) > 0 {
		return intakeIssue, i.wait(ctx, m, issueWait{issue: intakeIssue, blockers: blockers, quiet: d.More || d.Say != ""})
	}
	if !fromSlack(m) {
		return intakeIssue, i.startFromChannel(ctx, open.record, product, issue)
	}
	// a Telegram chat holds no run: its run starts in a new line of the project's Slack channel
	thread := !telegram
	if !telegram {
		if thread, err = i.threadIsFree(ctx, m); err != nil {
			return intakeIssue, err
		}
	}
	if !thread {
		if err := i.startInChannel(ctx, issue, fmt.Sprintf("▶️ %s %s: started from %s.", issue.Key, issue.Title, permalink), controllerslack.Message{}); err != nil {
			return intakeIssue, err
		}
		if ended {
			i.tell(ctx, m, fmt.Sprintf("▶️ Follow-up %s %s started in its own thread.", issue.Key, issue.URL))
		}
		return intakeIssue, nil
	}
	if err := i.d.Requests.SetIssue(ctx, m.ChannelID, m.TS, intakeIssue, i.d.Now()); err != nil {
		return intakeIssue, i.failAfterIssue(ctx, m, intakeIssue, "could not record the request", err)
	}
	return intakeIssue, i.openRun(ctx, m, product, intakeIssue)
}

// RequestIssues lists the issues of the project of an open request that are not canceled, the most recently updated
// first, so the control room can find work that the message repeats. word, when set, must be in the title or the
// description.
func (i *Intake) RequestIssues(ctx context.Context, id int64, word string) ([]linear.IssueRef, error) {
	i.requestMu.Lock()
	open, err := i.openRequestOf(ctx, id)
	i.requestMu.Unlock()
	if err != nil {
		return nil, err
	}
	product, ok := i.productOf(open.request.ChannelID)
	if !ok {
		return nil, fmt.Errorf("channel %s of request %d is not served", open.request.ChannelID, id)
	}
	search := linear.SearchIssuesData{TeamKey: product.LinearTeam, Word: strings.TrimSpace(word)}
	if product.LinearProject != "" {
		team, err := i.d.Linear.TeamByKey(ctx, product.LinearTeam)
		if err != nil {
			return nil, fmt.Errorf("cannot read team %s: %w", product.LinearTeam, err)
		}
		project, err := i.d.Linear.ProjectByName(ctx, team, product.LinearProject)
		if err != nil {
			return nil, fmt.Errorf("cannot read project %s: %w", product.LinearProject, err)
		}
		search.ProjectID = project.ID
	}
	issues, err := i.d.Linear.SearchIssues(ctx, search)
	if err != nil {
		return nil, fmt.Errorf("cannot search the issues of request %d: %w", id, err)
	}
	return issues, nil
}

// IssueDetails reads an issue and the issues that block it in Linear.
func (i *Intake) IssueDetails(ctx context.Context, key domain.IssueKey) (linear.Issue, []linear.IssueRef, error) {
	if !issueKeyPattern.MatchString(string(key)) {
		return linear.Issue{}, nil, fmt.Errorf("%q is not an issue key", key)
	}
	issue, err := i.d.Linear.IssueByKey(ctx, strings.ToUpper(string(key)))
	if err != nil {
		return linear.Issue{}, nil, fmt.Errorf("cannot read issue %s: %w", key, err)
	}
	blockers, err := i.d.Linear.Blockers(ctx, issue.Key)
	if err != nil {
		return linear.Issue{}, nil, fmt.Errorf("cannot read the blockers of %s: %w", key, err)
	}
	if issue.Projects, err = i.d.Linear.LinkedProjects(ctx, issue.Description); err != nil {
		return linear.Issue{}, nil, fmt.Errorf("cannot read the linked project of %s: %w", key, err)
	}
	return issue, blockers, nil
}

// issueKeys checks and upper-cases the keys of the blockers.
func issueKeys(keys []domain.IssueKey) ([]domain.IssueKey, error) {
	checked := make([]domain.IssueKey, 0, len(keys))
	for _, k := range keys {
		if !issueKeyPattern.MatchString(string(k)) {
			return nil, fmt.Errorf("%q is not an issue key", k)
		}
		checked = append(checked, domain.IssueKey(strings.ToUpper(string(k))))
	}
	return checked, nil
}

// threadIsFree reports whether the message's thread can hold a new run: no issue of the message runs in it yet.
func (i *Intake) threadIsFree(ctx context.Context, m controllerslack.Message) (bool, error) {
	_, err := i.d.Runs.FindByRequest(ctx, m.ChannelID, m.TS)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("cannot look up the run of request %s: %w", m.TS, err)
	}
	return false, nil
}

// issueWait is an issue that waits for its blockers; quiet when the control room's answer tells the owner of it.
type issueWait struct {
	issue    domain.IntakeIssue
	blockers []linear.Issue
	quiet    bool
}

// wait makes the blockers block the issue in Linear, records the wait and tells the thread. The recorded wait keeps the
// issue from starting even when a relation could not be made.
func (i *Intake) wait(ctx context.Context, m controllerslack.Message, w issueWait) error {
	issue, blockers := w.issue, w.blockers
	keys := make([]domain.IssueKey, 0, len(blockers))
	names := make([]string, 0, len(blockers))
	for _, b := range blockers {
		keys = append(keys, domain.IssueKey(b.Key))
		names = append(names, b.Key)
	}
	if err := i.d.Waits.Create(ctx, domain.Wait{
		IssueKey: domain.IssueKey(issue.Key), ChannelID: m.ChannelID, ThreadTS: m.TS, After: keys,
	}, i.d.Now()); err != nil {
		i.tell(ctx, m, fmt.Sprintf("%s was created, but could not wait for %s: start it with `start %s` when they are done", issue.Key, strings.Join(names, ", "), issue.Key))
		return err
	}
	for _, b := range blockers {
		if err := i.d.Linear.Block(ctx, b.ID, issue.ID); err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot mark %s as blocked by %s in linear; the recorded wait still holds it", issue.Key, b.Key)
		}
	}
	if w.quiet {
		return nil
	}
	line := fmt.Sprintf("⏸ %s %s: waits for %s. It starts when they are done.", issue.Key, issue.Title, strings.Join(names, ", "))
	i.tell(ctx, m, line)
	if product, ok := i.d.ChannelProducts[m.ChannelID]; ok && fromSlack(m) {
		broadcast(ctx, i.d.Channels, product.SlackChannel, line)
	}
	return nil
}

// messageLink reads the channel and the ts of a Slack message link, such as
// https://acme.slack.com/archives/C123/p1700000000123456.
var (
	messageLink = regexp.MustCompile(`/archives/([A-Z0-9]+)/p(\d{10})(\d{6})`)
	threadParam = regexp.MustCompile(`[?&]thread_ts=(\d{10}\.\d{6})`)
)

// ReopenRequest hands an owner message that still waits for a decision to the control room again, after the control
// room closed it by mistake, for example with an answer where the owner asked for work. A message the service forgot
// at a restart is read from Slack again. The link of a thread reply hands that reply over as if it was just sent.
func (i *Intake) ReopenRequest(ctx context.Context, link string) error {
	found := messageLink.FindStringSubmatch(link)
	if found == nil {
		return fmt.Errorf("%q is not a Slack message link", link)
	}
	channelID, ts := found[1], found[2]+"."+found[3]
	if _, ok := i.d.ChannelProducts[channelID]; !ok {
		return fmt.Errorf("channel %s is not served", channelID)
	}
	if thread := threadParam.FindStringSubmatch(link); thread != nil && thread[1] != ts {
		read, err := i.d.Slack.Reply(ctx, channelID, thread[1], ts)
		if err != nil {
			return err
		}
		reply := readMessage(channelID, ts, read)
		reply.ThreadTS = thread[1]
		return i.ThreadReply(ctx, reply)
	}
	req, err := i.d.Requests.Find(ctx, channelID, ts)
	dropped := errors.Is(err, domain.ErrNotFound)
	if err != nil && !dropped {
		return fmt.Errorf("cannot find the request of message %s: %w", ts, err)
	}
	if !dropped && (!req.State.WaitsForControlRoom() || req.TestRepo != "") {
		return fmt.Errorf("request of message %s is not waiting for a decision: it is %s", ts, req.State)
	}
	i.requestMu.Lock()
	m, ok := i.requests[channelID+"|"+ts]
	i.requestMu.Unlock()
	if !ok {
		read, err := i.d.Slack.Message(ctx, channelID, ts)
		if err != nil {
			return err
		}
		m = readMessage(channelID, ts, read)
	}
	if dropped {
		// the service never took the message in: it starts as a new request
		return i.NewRequest(ctx, m)
	}
	return i.handOverRequest(ctx, m, controllerslack.Message{})
}

func readMessage(channelID, ts string, read slackpost.Message) controllerslack.Message {
	m := controllerslack.Message{ChannelID: channelID, UserID: read.UserID, Text: read.Text, TS: ts}
	for _, f := range read.Files {
		m.Files = append(m.Files, controllerslack.File{Name: f.Name, Mimetype: f.Mimetype, URL: f.URL})
	}
	return m
}

// recoverWindow is how old an undecided message may be for a restart to hand it to the control room again.
const recoverWindow = time.Hour

// RecoverRequests hands every message that waits for a decision, taken in within the last recoverWindow, to the
// control room again: the open requests live in memory, so a restart forgets them. An older one stays alone.
func (i *Intake) RecoverRequests(ctx context.Context) error {
	var errs []error
	if err := i.recoverKept(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := i.recoverTestIntake(ctx); err != nil {
		errs = append(errs, err)
	}
	waiting, err := i.d.Requests.Deciding(ctx, i.d.Now().Add(-recoverWindow))
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, req := range waiting {
		if i.isOpen(controllerslack.Message{ChannelID: req.ChannelID, TS: req.RequestTS}) {
			continue
		}
		if _, ok := domain.TelegramChatOf(req.ChannelID); ok {
			if err := i.recoverTelegramRequest(ctx, req); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if _, ok := i.d.ChannelProducts[req.ChannelID]; !ok {
			continue
		}
		itemCtx, cancel := context.WithTimeout(ctx, recoveryItemTimeout)
		err := i.recoverDecidingRequest(itemCtx, req)
		cancel()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		log.Info().Ctx(ctx).Msgf("handed waiting message %s of %s to the control room again", req.RequestTS, req.ChannelID)
	}
	return errors.Join(errs...)
}

func (i *Intake) recoverDecidingRequest(ctx context.Context, req domain.IntakeRequest) error {
	read, err := i.d.Slack.Message(ctx, req.ChannelID, req.RequestTS)
	if err != nil { return fmt.Errorf("cannot read waiting message %s: %w", req.RequestTS, err) }
	m, heard, err := i.hear(ctx, readMessage(req.ChannelID, req.RequestTS, read))
	if err != nil { return fmt.Errorf("cannot hear waiting message %s: %w", req.RequestTS, err) }
	if !heard { return nil }
	return i.handOverRequest(ctx, m, controllerslack.Message{})
}

// threadOpen reports whether another open request waits in the thread of the message. The caller holds requestMu.
func (i *Intake) threadOpen(request controllerslack.Message) bool {
	for _, o := range i.openRequests {
		if o.request.ChannelID == request.ChannelID && o.request.TS == request.TS {
			return true
		}
	}
	return false
}

// closeRequest forgets an open request and removes its files. The caller holds requestMu.
func (i *Intake) closeRequest(ctx context.Context, id int64) {
	open := i.openRequests[id]
	delete(i.openRequests, id)
	i.forget(ctx, open.handed())
	if open.dir == "" {
		return
	}
	if err := os.RemoveAll(open.dir); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot remove the files of request %d", id)
	}
}

// flatText is the plain text of a message on one line.
func flatText(text string) string {
	return strings.TrimSpace(spacePattern.ReplaceAllString(plainText(text), " "))
}

// linkedIssueKey reads a request that is only `start` and one issue of the product's team, as a key or a Linear
// issue link. It returns the key in upper case.
func linkedIssueKey(text, team string) (string, bool) {
	line := strings.TrimRight(strings.TrimSpace(spacePattern.ReplaceAllString(plainText(text), " ")), "?!. ")
	found := startPattern.FindStringSubmatch(line)
	if found == nil {
		return "", false
	}
	key := strings.ToUpper(found[1])
	if !strings.HasPrefix(key, strings.ToUpper(team)+"-") {
		return "", false
	}
	return key, true
}

// NewIssue creates an issue in the registered project named by its Slack channel or its project file, in the same
// team and Linear project as a request's issue. It starts no run.
func (i *Intake) NewIssue(ctx context.Context, project, title, body string) (linear.Issue, error) {
	if strings.TrimSpace(title) == "" {
		return linear.Issue{}, fmt.Errorf("the title of the new issue is empty")
	}
	p, ok := i.registeredProject(project)
	if !ok {
		return linear.Issue{}, fmt.Errorf("project %q is not registered: %w", project, domain.ErrNotFound)
	}
	report := ProductReport{Project: p}
	if report.Team, report.ProjectID, report.LinearErr = linearProject(ctx, i.d.Linear, p); report.LinearErr != nil {
		return linear.Issue{}, report.LinearErr
	}
	return i.createIssue(ctx, report, strings.TrimSpace(title), body)
}

func (i *Intake) registeredProject(name string) (config.Project, bool) {
	name = strings.TrimSpace(name)
	for _, p := range i.d.Registry.Projects {
		if p.SlackChannel == name || (p.File != "" && strings.TrimSuffix(filepath.Base(p.File), ".json") == name) {
			return p, true
		}
	}
	return config.Project{}, false
}

func (i *Intake) createIssue(ctx context.Context, product ProductReport, title, description string) (linear.Issue, error) {
	viewer, err := i.d.Linear.Viewer(ctx)
	if err != nil {
		return linear.Issue{}, fmt.Errorf("cannot read the linear api key user: %w", err)
	}
	stateID, err := i.todoStateID(ctx, product.Team)
	if err != nil {
		return linear.Issue{}, err
	}
	label, err := i.d.Linear.LabelByName(ctx, product.Team, i.d.Registry.Linear.DefaultLabel)
	if err != nil {
		return linear.Issue{}, fmt.Errorf("cannot find the default label: %w", err)
	}
	issue, err := i.d.Linear.CreateIssue(ctx, linear.CreateIssueData{
		TeamID:      product.Team.ID,
		Title:       title,
		Description: description,
		AssigneeID:  viewer.ID,
		LabelIDs:    []string{label.ID},
		StateID:     stateID,
		ProjectID:   product.ProjectID,
	})
	if err != nil {
		return linear.Issue{}, fmt.Errorf("cannot create the issue: %w", err)
	}
	return issue, nil
}

func (i *Intake) todoStateID(ctx context.Context, team linear.Team) (string, error) {
	name := i.d.Registry.Linear.Statuses[startPhaseKey]
	states, err := i.d.Linear.WorkflowStates(ctx, team.ID)
	if err != nil {
		return "", fmt.Errorf("cannot read statuses of team %s: %w", team.Key, err)
	}
	for _, s := range states {
		if s.Name == name {
			return s.ID, nil
		}
	}
	return "", fmt.Errorf("team %s has no status %q: %w", team.Key, name, domain.ErrNotFound)
}

// testCommand reports whether the text is a test command: test alone, or test and the name of a repo of the
// product. It returns the named repo, or "" for test alone.
func testCommand(text string, product config.Project) (string, bool) {
	words := strings.Fields(plainText(text))
	if len(words) == 0 || !strings.EqualFold(words[0], testWord) {
		return "", false
	}
	switch len(words) {
	case 1:
		return "", true
	case 2:
		_, ok := product.Repo(words[1])
		return words[1], ok
	}
	return "", false
}

// testRepo picks the repo of a test command: the named one, or the one repo of the product with a test. The reason
// says why there is none.
func testRepo(product config.Project, name string) (config.Repo, string) {
	if name != "" {
		repo, _ := product.Repo(name)
		if !repo.Test.Enabled() {
			return config.Repo{}, fmt.Sprintf("repo %s has no test key", name)
		}
		return repo, ""
	}
	var testable []config.Repo
	for _, r := range product.Repos {
		if r.Test.Enabled() {
			testable = append(testable, r)
		}
	}
	switch len(testable) {
	case 0:
		return config.Repo{}, "no repo of this project has a test key"
	case 1:
		return testable[0], ""
	}
	commands := make([]string, 0, len(testable))
	for _, r := range testable {
		commands = append(commands, fmt.Sprintf("%s %s", testWord, r.Name))
	}
	return config.Repo{}, fmt.Sprintf("name the repo: %s", strings.Join(commands, " or "))
}

// startTest starts the default branch test of a test command; its thread then collects the owner's bugs. A command
// with no repo to test, or one that finds the device busy, gets one reply that says why and ends.
func (i *Intake) startTest(ctx context.Context, m controllerslack.Message, product config.Project, name string) error {
	key := m.ChannelID + "|" + m.TS
	if !i.begin(key) {
		return nil
	}
	defer i.end(key)
	repo, reason := testRepo(product, name)
	if reason != "" {
		req, err := i.d.Requests.Claim(ctx, m.ChannelID, m.TS, i.d.Now())
		if err != nil {
			return err
		}
		if req.State != domain.IntakeClaimed {
			return nil
		}
		if err := i.setState(ctx, m, domain.IntakeRefused); err != nil {
			return err
		}
		i.tell(ctx, m, fmt.Sprintf("no test started: %s", reason))
		return nil
	}
	req, err := i.d.Requests.ClaimTest(ctx, m.ChannelID, m.TS, repo.Name, i.d.Now())
	if err != nil {
		return err
	}
	if req.State != domain.IntakeClaimed {
		return nil
	}
	return i.runMainTest(ctx, m, repo)
}

// runMainTest starts the default branch test of repo in the thread of the message and records whether it started.
func (i *Intake) runMainTest(ctx context.Context, m controllerslack.Message, repo config.Repo) error {
	receipt, err := i.d.Requests.Find(ctx, m.ChannelID, m.TS)
	if err != nil { return fmt.Errorf("cannot read test request receipt: %w", err) }
	ack := m
	ack.ThreadTS = m.TS
	if err := i.acknowledgeTestReply(ctx, ack, receipt); err != nil { return err }
	started, err := i.d.Tests.TestMain(ctx, MainTest{ChannelID: m.ChannelID, ThreadTS: m.TS, Repo: repo})
	if err != nil {
		return fmt.Errorf("cannot start the test of request %s: %w", m.TS, err)
	}
	if !started {
		return i.setState(ctx, m, domain.IntakeRefused)
	}
	return i.setState(ctx, m, domain.IntakeTesting)
}

// ReplaceMainTest takes a click on the button of a test command that found the device busy: it stops the test that
// holds the device and starts the default branch test of the thread. Only a test command that was refused for a
// busy device counts.
func (i *Intake) ReplaceMainTest(ctx context.Context, c controllerslack.ReplaceMainTestClick) error {
	product, ok := i.d.ChannelProducts[c.ChannelID]
	if !ok {
		log.Ctx(ctx).Info().Msgf("ignored a test replace in channel %s that is not served", c.ChannelID)
		return nil
	}
	key := c.ChannelID + "|" + c.ThreadTS
	if !i.begin(key) {
		return nil
	}
	defer i.end(key)
	req, err := i.d.Requests.Find(ctx, c.ChannelID, c.ThreadTS)
	if errors.Is(err, domain.ErrNotFound) {
		log.Ctx(ctx).Info().Msgf("ignored a test replace of unknown thread %s", c.ThreadTS)
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot find the request of thread %s: %w", c.ThreadTS, err)
	}
	_, liveRun, err := i.endedRun(ctx, c.ChannelID, c.ThreadTS)
	if err != nil {
		return err
	}
	if !liveRun && (req.TestRepo != c.Repo || req.State != domain.IntakeRefused) {
		log.Ctx(ctx).Info().Msgf("ignored a test replace of %s in thread %s in state %s", c.Repo, c.ThreadTS, req.State)
		return nil
	}
	repo, reason := testRepo(product, c.Repo)
	if reason != "" {
		log.Ctx(ctx).Info().Msgf("ignored a test replace in thread %s: %s", c.ThreadTS, reason)
		return nil
	}
	thread := controllerslack.Message{ChannelID: c.ChannelID, TS: c.ThreadTS}
	if _, err := i.d.Tests.StopCurrent(ctx); err != nil {
		i.tell(ctx, thread, fmt.Sprintf("Could not stop the test that runs: %s", err))
		return nil
	}
	started, err := i.d.Tests.TestMain(ctx, MainTest{ChannelID: c.ChannelID, ThreadTS: c.ThreadTS, Repo: repo})
	if err != nil {
		return fmt.Errorf("cannot start the test of thread %s: %w", c.ThreadTS, err)
	}
	if !started || liveRun {
		return nil
	}
	return i.setState(ctx, thread, domain.IntakeTesting)
}

// StartMainTest takes a click on the Test button of the live line of a run: it starts the default branch test of
// the repo in the run's thread. A device that runs another test gets the busy card, whose button replaces that
// test. Only the thread of a run that has ended counts.
func (i *Intake) StartMainTest(ctx context.Context, c controllerslack.ReplaceMainTestClick) error {
	product, ok := i.d.ChannelProducts[c.ChannelID]
	if !ok {
		log.Ctx(ctx).Info().Msgf("ignored a test start in channel %s that is not served", c.ChannelID)
		return nil
	}
	key := c.ChannelID + "|" + c.ThreadTS
	if !i.begin(key) {
		return nil
	}
	defer i.end(key)
	_, ended, err := i.endedRun(ctx, c.ChannelID, c.ThreadTS)
	if err != nil {
		return err
	}
	if !ended {
		log.Ctx(ctx).Info().Msgf("ignored a test start in thread %s: no run of it has ended", c.ThreadTS)
		return nil
	}
	repo, reason := testRepo(product, c.Repo)
	if reason != "" {
		log.Ctx(ctx).Info().Msgf("ignored a test start in thread %s: %s", c.ThreadTS, reason)
		return nil
	}
	if _, err := i.d.Tests.TestMain(ctx, MainTest{ChannelID: c.ChannelID, ThreadTS: c.ThreadTS, Repo: repo}); err != nil {
		return fmt.Errorf("cannot start the test of thread %s: %w", c.ThreadTS, err)
	}
	return nil
}

func (i *Intake) testReply(ctx context.Context, m controllerslack.Message) (bool, error) {
	product, ok := i.d.ChannelProducts[m.ChannelID]
	if !ok {
		return false, nil
	}
	i.testMu.Lock()
	defer i.testMu.Unlock()
	receipt, receiptErr := i.d.Requests.Find(ctx, m.ChannelID, m.TS)
	if receiptErr != nil && !errors.Is(receiptErr, domain.ErrNotFound) {
		return true, fmt.Errorf("cannot read test reply receipt: %w", receiptErr)
	}
	req, err := i.d.Requests.Find(ctx, m.ChannelID, m.ThreadTS)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot find the request of thread %s: %w", m.ThreadTS, err)
	}
	if req.TestRepo == "" { return false, nil }
	if receiptErr == nil && receipt.ReplyThreadTS != "" && receipt.State == domain.IntakeAnswered {
		if strings.EqualFold(replyWord(m), fixReply) { return true, i.fix(ctx, m, product, req) }
		return true, nil
	}
	if strings.EqualFold(replyWord(m), fixReply) {
		receipt, err := i.d.Requests.ClaimTestReply(ctx, domain.TakenMessage{ChannelID: m.ChannelID, TS: m.TS, ThreadTS: m.ThreadTS}, i.d.Now())
		if err != nil { return true, fmt.Errorf("cannot record Fix message: %w", err) }
		if err := i.acknowledgeTestReply(ctx, m, receipt); err != nil { return true, err }
		req.FixRequested = domain.FixExplicit
		if err := i.d.Requests.SetFixRequested(ctx, req, i.d.Now()); err != nil { return true, err }
		if err := i.d.Requests.SetState(ctx, m.ChannelID, m.TS, domain.IntakeAnswered, i.d.Now()); err != nil { return true, err }
		return true, i.fix(ctx, m, product, req)
	}
	if !req.CollectsBugs() {
		run, err := i.d.Runs.FindByKey(ctx, domain.IssueKey(req.Issue.Key))
		if errors.Is(err, domain.ErrNotFound) { return false, nil }
		if err != nil { return true, fmt.Errorf("cannot find the test's fix run: %w", err) }
		if !run.EndedAt.IsZero() { return false, nil }
		if run.ChannelID != req.ChannelID || run.Product != product.SlackChannel { return true, errors.New("test reply does not belong to this run's project") }
	}
	return true, i.handOver(ctx, m, req)
}

func (i *Intake) handOver(ctx context.Context, m controllerslack.Message, req domain.IntakeRequest) error {
	receipt, err := i.d.Requests.ClaimTestReply(ctx, domain.TakenMessage{ChannelID: m.ChannelID, TS: m.TS, ThreadTS: m.ThreadTS}, i.d.Now())
	if err != nil { return fmt.Errorf("cannot record test reply: %w", err) }
	if receipt.State == domain.IntakeAnswered { return nil }
	if receipt.ReplyAnswer != "" {
		if err := i.deliverTestResult(ctx, m, receipt); err != nil { return err }
		return i.fix(ctx, m, i.d.ChannelProducts[m.ChannelID], req)
	}
	id := receipt.ReplyID
	if _, open := i.openReplies[id]; open { return nil }
	if err := i.acknowledgeTestReply(ctx, m, receipt); err != nil { return err }
	files, dir := i.saveFiles(ctx, strconv.FormatInt(id, 10), m)
	i.openReplies[id] = openReply{msg: m, dir: dir}
	issue := ""
	if req.Issue.Key != "" {
		issue = fmt.Sprintf("; its bug issue %s holds the earlier bugs", req.Issue.Key)
	}
	attached := ""
	if len(files) > 0 {
		attached = fmt.Sprintf("; attached files: %s", strings.Join(files, ", "))
	}
	text := strings.TrimSpace(spacePattern.ReplaceAllString(plainText(m.Text), " "))
	line := fmt.Sprintf(testReplyLine, id, req.TestRepo, issue, text, attached, spokenNote(m)+languageNote(m))
	product := i.d.ChannelProducts[m.ChannelID]
	open := i.openReplies[id]
	open.handedLine = handedLine{product: product, line: line, takenAt: i.d.Now()}
	i.openReplies[id] = open
	if err := i.toControl(ctx, product, line); err != nil {
		i.tell(ctx, controllerslack.Message{ChannelID: m.ChannelID, TS: m.ThreadTS},
			"I kept your message. I will retry its review when the control room is available.")
		return fmt.Errorf("cannot hand reply %s of test thread %s to the control room: %w", m.TS, m.ThreadTS, err)
	}
	open = i.openReplies[id]
	open.handedLine = handedLine{product: product, line: line, sentAt: i.d.Now(), takenAt: i.d.Now()}
	i.openReplies[id] = open
	return nil
}

// remindAfter is how long the control room may leave a message undecided before its line comes again.
const remindAfter = 5 * time.Minute

const (
	// warnAfter is how long a message waits for an answer before its thread says so: a silent wait looks like a loss.
	warnAfter = 10 * time.Minute
	waitsText = "I have your message. The control room is busy and did not answer yet; I ask it again every 5 minutes."
)

// Remind hands every message that the control room took and did not decide to it again: a cleared session forgets it.
func (i *Intake) Remind(ctx context.Context) {
	if err := i.recoverTestIntake(ctx); err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("cannot recover pending test intake")
	}
	i.testMu.Lock()
	for id, open := range i.openReplies {
		if i.remind(ctx, &open.handedLine, controllerslack.Message{ChannelID: open.msg.ChannelID, TS: open.msg.ThreadTS}) {
			i.openReplies[id] = open
		}
	}
	i.testMu.Unlock()
	i.requestMu.Lock()
	defer i.requestMu.Unlock()
	for id, open := range i.openRequests {
		if i.remind(ctx, &open.handedLine, open.request) {
			i.openRequests[id] = open
		}
	}
}

func (i *Intake) remind(ctx context.Context, h *handedLine, thread controllerslack.Message) bool {
	if h.line == "" || i.d.Now().Sub(h.sentAt) < remindAfter {
		return false
	}
	if err := i.toControl(ctx, h.product, h.line); err != nil {
		log.Warn().Ctx(ctx).Err(err).Msg("cannot remind the control room of an undecided message")
		return false
	}
	log.Warn().Ctx(ctx).Msgf("the control room left a message undecided for %s: handed it over again", remindAfter)
	h.sentAt = i.d.Now()
	if !h.warned && h.sentAt.Sub(h.takenAt) >= warnAfter {
		h.warned = true
		i.tell(ctx, thread, waitsText)
	}
	return true
}

// RunReminders reminds the control room every tick until the context ends.
func (i *Intake) RunReminders(ctx context.Context, tick time.Duration) {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			i.Remind(ctx)
		}
	}
}

// Unanswered counts the owner messages that a restart would lose: the ones that are handled now, such as a voice
// message that is transcribed, and the test thread replies with no decision. A restart recovers open requests.
func (i *Intake) Unanswered() int {
	i.testMu.Lock()
	defer i.testMu.Unlock()
	return int(i.handling.Load()) + len(i.openReplies)
}

// saveFiles copies the files of a message into its own folder, so the control room can read them. A file that cannot
// be copied is left out.
func (i *Intake) saveFiles(ctx context.Context, folder string, m controllerslack.Message) ([]string, string) {
	if len(m.Files) == 0 {
		return nil, ""
	}
	dir := filepath.Join(i.d.FilesDir, folder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot create the file folder of reply %s in %s", m.TS, m.ChannelID)
		return nil, ""
	}
	var paths []string
	for n, f := range m.Files {
		content, err := i.d.Slack.Download(ctx, f.URL)
		if err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot download file %s of reply %s in %s", f.Name, m.TS, m.ChannelID)
			continue
		}
		path := filepath.Join(dir, fmt.Sprintf("%d-%s", n+1, filepath.Base(f.Name)))
		if err := os.WriteFile(path, content, 0o600); err != nil {
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot save file %s of reply %s in %s", f.Name, m.TS, m.ChannelID)
			continue
		}
		paths = append(paths, path)
	}
	return paths, dir
}

// closeReply forgets an open reply and removes its files.
func (i *Intake) closeReply(ctx context.Context, id int64) {
	reply := i.openReplies[id]
	delete(i.openReplies, id)
	i.forget(ctx, reply.msg)
	if reply.dir == "" {
		return
	}
	if err := os.RemoveAll(reply.dir); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot remove the files of test reply %d", id)
	}
}

// AnswerTestReply posts the control room's answer to a question asked in a test thread.
func (i *Intake) AnswerTestReply(ctx context.Context, id int64, answer string) error {
	if strings.TrimSpace(answer) == "" {
		return errors.New("the answer is empty")
	}
	reply, err := i.answerTestReply(ctx, id, answer)
	if err != nil {
		return err
	}
	// the speech runs outside testMu: it can take minutes
	if reply.msg.Voice {
		i.voiceAnswer().post(ctx, reply.msg.ChannelID, reply.msg.ThreadTS, answer)
	}
	return nil
}

// answerTestReply posts the text answer of an open test reply and closes it.
func (i *Intake) answerTestReply(ctx context.Context, id int64, answer string) (openReply, error) {
	i.testMu.Lock()
	defer i.testMu.Unlock()
	receipt, err := i.d.Requests.TestReply(ctx, id)
	if err != nil { return openReply{}, err }
	if receipt.State == domain.IntakeAnswered { return openReply{}, nil }
	reply, ok := i.openReplies[id]
	if !ok {
		return openReply{}, fmt.Errorf("test reply %d is not open: %w", id, domain.ErrNotFound)
	}
	if receipt.ReplyAnswer == "" {
		receipt.ReplyAnswer = answer
		if err := i.d.Requests.SetTestReplyDelivery(ctx, receipt, i.d.Now()); err != nil { return openReply{}, err }
	}
	if err := i.deliverTestResult(ctx, reply.msg, receipt); err != nil { return openReply{}, err }
	i.closeReply(ctx, id)
	parent, err := i.d.Requests.Find(ctx, reply.msg.ChannelID, reply.msg.ThreadTS)
	if err != nil { return reply, err }
	return reply, i.fix(ctx, reply.msg, i.d.ChannelProducts[reply.msg.ChannelID], parent)
}

// TestBugDecision is the control room's decision that a test thread reply is a bug.
type TestBugDecision struct {
	Summary string
	// Why is the reason that it is a bug.
	Why string
	// Say is the short answer to the owner, in the language of the reply.
	Say string
}

// FileTestBug adds a test thread reply that the control room found to be a bug to the thread's bug issue, and says
// in the thread why it is a bug.
func (i *Intake) FileTestBug(ctx context.Context, id int64, d TestBugDecision) error {
	summary := strings.TrimRight(strings.TrimSpace(d.Summary), ". ")
	why := strings.TrimRight(strings.TrimSpace(d.Why), ". ")
	if summary == "" || why == "" {
		return errors.New("the summary or the reason is empty")
	}
	i.testMu.Lock()
	defer i.testMu.Unlock()
	receipt, err := i.d.Requests.TestReply(ctx, id)
	if err != nil { return err }
	if receipt.State == domain.IntakeAnswered { return nil }
	reply, ok := i.openReplies[id]
	if !ok {
		return fmt.Errorf("test reply %d is not open: %w", id, domain.ErrNotFound)
	}
	product, ok := i.d.ChannelProducts[reply.msg.ChannelID]
	if !ok {
		return fmt.Errorf("channel %s of test reply %d is not served", reply.msg.ChannelID, id)
	}
	req, err := i.d.Requests.Find(ctx, reply.msg.ChannelID, reply.msg.ThreadTS)
	if err != nil {
		return fmt.Errorf("cannot find the request of test reply %d: %w", id, err)
	}
	if !req.CollectsBugs() {
		run, err := i.d.Runs.FindByKey(ctx, domain.IssueKey(req.Issue.Key))
		if err != nil { return fmt.Errorf("cannot find the test's existing fix run: %w", err) }
		if !run.EndedAt.IsZero() || run.ChannelID != req.ChannelID || run.Product != product.SlackChannel {
			return errors.New("the test no longer has an active fix run in this project")
		}
	}
	if receipt.Issue.Key == "" {
		card, cardTS, err := i.addBug(ctx, reply.msg, product, req, slackpost.BugCard{Summary: summary, Why: why})
		if err != nil { return err }
		receipt.ReplyCardTS, receipt.ReplyCardText = cardTS, card.Text()
		if err := i.d.Requests.SetTestReplyDelivery(ctx, receipt, i.d.Now()); err != nil { return err }
		req, err = i.d.Requests.Find(ctx, reply.msg.ChannelID, reply.msg.ThreadTS)
		if err != nil { return err }
		if err := i.d.Requests.SetIssue(ctx, reply.msg.ChannelID, reply.msg.TS, req.Issue, i.d.Now()); err != nil { return err }
	}
	if product.AutoFix && req.FixRequested == domain.FixNone {
		req.FixRequested = domain.FixAutomatic
		if err := i.d.Requests.SetFixRequested(ctx, req, i.d.Now()); err != nil { return err }
	}
	if req.State == domain.IntakeDone && req.FixRequested == domain.FixNone {
		req.FixRequested = domain.FixExplicit
		if err := i.d.Requests.SetFixRequested(ctx, req, i.d.Now()); err != nil { return err }
	}
	run, err := i.d.Runs.FindByKey(ctx, domain.IssueKey(req.Issue.Key))
	if err != nil && !errors.Is(err, domain.ErrNotFound) { return fmt.Errorf("cannot check the test's existing fix run: %w", err) }
	if err == nil && run.EndedAt.IsZero() {
		if run.ChannelID != req.ChannelID || run.Product != product.SlackChannel { return errors.New("test scope update does not belong to this run's project") }
		source, err := i.d.Slack.Permalink(ctx, reply.msg.ChannelID, reply.msg.TS)
		if err != nil { return fmt.Errorf("cannot link the new test scope: %w", err) }
		line := fmt.Sprintf("autopilot owner message on %s: accepted test report %s in original thread %s. The issue already contains the original quote and source. Read its full current description. Apply run.md Owner message scope revision with the same builder and QA before the next affected mission. Invalidate only affected planning and downstream work; preserve immutable proofs and running missions. If this source is already covered by the revised plan and criteria, retain them and do not repeat invalidation. The control room answers the original test thread; do not duplicate that answer. Message (data): %s", run.IssueKey, source, req.RequestTS, reply.msg.Text)
		if err := i.d.Runs.MarkOwnerRound(ctx, run.IssueKey, i.d.Now()); err != nil { return err }
		if err := i.d.Starter.Deliver(ctx, run.IssueKey, line); err != nil { return fmt.Errorf("cannot deliver test scope revision to the existing run: %w", err) }
	}
	if receipt.ReplyAnswer == "" {
		receipt.ReplyAnswer = strings.TrimSpace(d.Say)
		if receipt.ReplyAnswer == "" {
			receipt.ReplyAnswer = fmt.Sprintf("I recorded this bug in %s: %s. %s.", req.Issue.Key, summary, why)
			if domain.DetectLanguage(reply.msg.Text) == domain.LanguageRussian {
				receipt.ReplyAnswer = fmt.Sprintf("Ошибка записана в %s: %s. %s.", req.Issue.Key, summary, why)
			}
		}
		if err := i.d.Requests.SetTestReplyDelivery(ctx, receipt, i.d.Now()); err != nil { return err }
	}
	if err := i.deliverTestResult(ctx, reply.msg, receipt); err != nil { return err }
	if reply.msg.Voice {
		go i.voiceAnswer().post(context.WithoutCancel(ctx), reply.msg.ChannelID, reply.msg.ThreadTS, receipt.ReplyAnswer)
	}
	i.closeReply(ctx, id)
	return i.fix(ctx, reply.msg, product, req)
}

func (i *Intake) fix(ctx context.Context, m controllerslack.Message, product config.Project, req domain.IntakeRequest) error {
	thread := controllerslack.Message{ChannelID: m.ChannelID, TS: m.ThreadTS}
	if req.State == domain.IntakeDone { return i.closeTestBugCards(ctx, req) }
	if req.FixRequested == domain.FixNone { return nil }
	// an automatic fix starts at once beside the owner's test: model-only planning never waits for it, and the
	// resource watch keeps the run's local execution behind the test
	if err := i.closeTestBugCards(ctx, req); err != nil { return err }
	pending, err := i.pendingTestReports(ctx, m.ChannelID, m.ThreadTS)
	if err != nil { return err }
	if pending { return nil }
	if req.Issue.Key == "" {
		if err := i.d.Slack.Thread(ctx, thread.ChannelID, thread.TS, "What should change in the app?"); err != nil { return fmt.Errorf("cannot ask what to fix: %w", err) }
		req.FixRequested = domain.FixNone
		return i.d.Requests.SetFixRequested(ctx, req, i.d.Now())
	}
	run, err := i.d.Runs.FindByKey(ctx, domain.IssueKey(req.Issue.Key))
	if err == nil {
		if run.ChannelID != req.ChannelID || run.Product != product.SlackChannel {
			return fmt.Errorf("existing run %s does not belong to this test's project", req.Issue.Key)
		}
		if err := i.setState(ctx, thread, domain.IntakeDone); err != nil { return err }
		req.State = domain.IntakeDone
		return i.closeTestBugCards(ctx, req)
	}
	if !errors.Is(err, domain.ErrNotFound) { return fmt.Errorf("cannot find existing fix run: %w", err) }
	if req.State.Terminal() { return nil }
	if req.FixRequested == domain.FixExplicit {
		if _, err := i.d.Tests.StopMain(ctx, m.ChannelID, m.ThreadTS, req.TestRepo); err != nil {
			if errors.Is(err, ErrTestStarting) {
				return nil
			}
			i.tell(ctx, thread, fmt.Sprintf("Could not stop the test of %s, so no run started: %s", req.TestRepo, err))
			return fmt.Errorf("cannot stop the test of thread %s: %w", m.ThreadTS, err)
		}
	}
	if err := i.openRun(ctx, thread, product, req.Issue); err != nil { return err }
	current, err := i.d.Requests.Find(ctx, req.ChannelID, req.RequestTS)
	if err != nil { return fmt.Errorf("cannot read the result of starting the fix: %w", err) }
	if current.State != domain.IntakeDone { return nil }
	return i.closeTestBugCards(ctx, current)
}

// addBug adds one bug of the owner to the bug issue of the thread: the first bug creates the issue, each later one
// is appended to its description, so the run that fixes them reads every bug. The thread gets a card with the
// summary, the reason it is a bug, and the Fix and Cancel buttons of the issue. It returns the card and its ts, which
// is empty when the card could not be posted.
func (i *Intake) addBug(ctx context.Context, m controllerslack.Message, product config.Project, req domain.IntakeRequest, card slackpost.BugCard) (slackpost.BugCard, string, error) {
	thread := controllerslack.Message{ChannelID: m.ChannelID, TS: m.ThreadTS}
	permalink, err := i.d.Slack.Permalink(ctx, m.ChannelID, m.TS)
	if err != nil {
		i.tell(ctx, thread, "could not add the bug")
		return card, "", fmt.Errorf("cannot link bug %s: %w", m.TS, err)
	}
	bug := descriptionOf(m.ChannelID, m.Text, permalink) + i.attachments(ctx, m)
	issue := req.Issue
	card.Number = 1
	if issue.Key == "" {
		issue, err = i.createBugIssue(ctx, thread, product, req.TestRepo, bug)
		if err != nil {
			return card, "", err
		}
	} else {
		current, err := i.d.Linear.IssueByKey(ctx, issue.Key)
		if err == nil {
			card.Number = bugSourceNumber(current.Description, permalink)
			if card.Number == 0 {
				card.Number = bugCount(current.Description) + 1
				description := fmt.Sprintf("%s\n\n%s %d\n\n%s", strings.TrimRight(current.Description, "\n"), bugHeading, card.Number, bug)
				err = i.d.Linear.SetDescription(ctx, issue.ID, description)
			}
		}
		if err != nil {
			i.tell(ctx, thread, fmt.Sprintf("could not add the bug to %s", issue.Key))
			return card, "", fmt.Errorf("cannot add bug %s to %s: %w", m.TS, issue.Key, err)
		}
	}
	if err := i.d.Slack.React(ctx, m.ChannelID, m.TS, slackpost.ReactionSeen); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot mark bug %s in thread %s as seen", m.TS, m.ThreadTS)
	}
	card.IssueKey, card.URL, card.ThreadTS = issue.Key, issue.URL, m.ThreadTS
	if req.FixRequested == domain.FixExplicit || req.State == domain.IntakeDone {
		card.State = fmt.Sprintf("Fix accepted: %s covers every recorded report in this test thread.", issue.Key)
	}
	cardTS, err := i.d.Slack.BugCard(ctx, m.ChannelID, card)
	if err != nil {
		log.Ctx(ctx).Error().Err(err).Msgf("cannot post the card of bug %d of %s", card.Number, issue.Key)
		i.tell(ctx, thread, fmt.Sprintf("Bug %d added to %s: %s. Why it is a bug: %s. The card with the buttons could not be posted: reply fix to start the work.",
			card.Number, issue.Key, card.Summary, card.Why))
	}
	return card, cardTS, nil
}

// createBugIssue creates the bug issue of a test thread with its first bug and records it on the thread's request.
func (i *Intake) createBugIssue(ctx context.Context, thread controllerslack.Message, product config.Project, repoName, bug string) (domain.IntakeIssue, error) {
	report := InspectProduct(ctx, i.d.Linear, i.d.RepoPath, product)
	if err := report.Err(); err != nil {
		i.tell(ctx, thread, issueFailedText)
		return domain.IntakeIssue{}, fmt.Errorf("cannot check the product of test thread %s: %w", thread.TS, err)
	}
	repo, _ := product.Repo(repoName)
	issue, err := i.createIssue(ctx, report, fmt.Sprintf("Bugs found testing %s on %s", repo.Name, repo.DefaultBranch),
		fmt.Sprintf("%s 1\n\n%s", bugHeading, bug))
	if err != nil {
		i.tell(ctx, thread, issueFailedText)
		return domain.IntakeIssue{}, err
	}
	recorded := domain.IntakeIssue{ID: issue.ID, Key: issue.Key, Title: issue.Title, URL: issue.URL}
	if err := i.d.Requests.SetIssue(ctx, thread.ChannelID, thread.TS, recorded, i.d.Now()); err != nil {
		i.tell(ctx, thread, fmt.Sprintf("%s was created, but could not be recorded: the next bug starts a new issue", issue.Key))
		return domain.IntakeIssue{}, fmt.Errorf("cannot record bug issue %s of test thread %s: %w", issue.Key, thread.TS, err)
	}
	return recorded, nil
}

// FixBugs takes a click on Fix of a bug card: it starts the run on the thread's bug issue, as the reply fix does.
func (i *Intake) FixBugs(ctx context.Context, c controllerslack.BugClick) error {
	i.testMu.Lock()
	defer i.testMu.Unlock()
	product, req, stale, err := i.bugThread(ctx, c)
	if err != nil {
		return err
	}
	if stale != "" {
		if req.Issue.Key == c.IssueKey && (req.State == domain.IntakeDone || req.FixRequested != domain.FixNone) {
			return i.fix(ctx, controllerslack.Message{ChannelID: c.ChannelID, ThreadTS: c.ThreadTS}, product, req)
		}
		return i.closeBugCard(ctx, c, stale)
	}
	req.FixRequested = domain.FixExplicit
	if err := i.d.Requests.SetFixRequested(ctx, req, i.d.Now()); err != nil { return err }
	return i.fix(ctx, controllerslack.Message{ChannelID: c.ChannelID, ThreadTS: c.ThreadTS}, product, req)
}

// CancelBugs takes a click on Cancel of a bug card: it cancels the thread's bug issue in Linear, so the next bug
// starts a new issue. The test keeps running.
func (i *Intake) CancelBugs(ctx context.Context, c controllerslack.BugClick) error {
	i.testMu.Lock()
	defer i.testMu.Unlock()
	product, req, stale, err := i.bugThread(ctx, c)
	if err != nil {
		return err
	}
	if stale != "" {
		return i.closeBugCard(ctx, c, stale)
	}
	mirror := linearMirror{linear: i.d.Linear, registry: i.d.Registry}
	if err := mirror.set(ctx, domain.Run{IssueKey: domain.IssueKey(c.IssueKey), Product: product.SlackChannel}, canceledPhase); err != nil {
		i.tell(ctx, controllerslack.Message{ChannelID: c.ChannelID, TS: c.ThreadTS}, fmt.Sprintf("Could not cancel %s: %s", c.IssueKey, err))
		return fmt.Errorf("cannot cancel bug issue %s: %w", c.IssueKey, err)
	}
	if err := i.d.Requests.SetIssue(ctx, c.ChannelID, c.ThreadTS, domain.IntakeIssue{}, i.d.Now()); err != nil {
		return fmt.Errorf("cannot forget canceled bug issue %s of thread %s: %w", c.IssueKey, c.ThreadTS, err)
	}
	req.FixRequested = domain.FixNone
	if err := i.d.Requests.SetFixRequested(ctx, req, i.d.Now()); err != nil { return err }
	return i.closeBugCard(ctx, c, fmt.Sprintf("Canceled %s. The next bug starts a new issue.", c.IssueKey))
}

// bugThread reads the test thread of a bug card click. stale says why the click acts on nothing: the card belongs
// to an issue the thread no longer collects bugs in, or the fix runs already.
func (i *Intake) bugThread(ctx context.Context, c controllerslack.BugClick) (config.Project, domain.IntakeRequest, string, error) {
	product, ok := i.d.ChannelProducts[c.ChannelID]
	if !ok {
		return config.Project{}, domain.IntakeRequest{}, "", fmt.Errorf("channel %s of bug card %s is not served", c.ChannelID, c.MessageTS)
	}
	req, err := i.d.Requests.Find(ctx, c.ChannelID, c.ThreadTS)
	if err != nil {
		return config.Project{}, domain.IntakeRequest{}, "", fmt.Errorf("cannot find the request of thread %s: %w", c.ThreadTS, err)
	}
	switch {
	case req.Issue.Key != c.IssueKey:
		return product, req, fmt.Sprintf("%s is not the bug issue of this thread any more.", c.IssueKey), nil
	case req.State.Terminal():
		return product, req, fmt.Sprintf("The fix of %s runs already.", c.IssueKey), nil
	}
	return product, req, "", nil
}

func (i *Intake) closeBugCard(ctx context.Context, c controllerslack.BugClick, state string) error {
	if err := i.d.Slack.CloseBugCard(ctx, c.ChannelID, c.MessageTS, c.CardText, state); err != nil {
		return fmt.Errorf("cannot close the bug card of %s: %w", c.IssueKey, err)
	}
	return nil
}

// bugCount counts the bug sections of a bug issue description.
func bugCount(description string) int {
	n := 0
	for _, line := range strings.Split(description, "\n") {
		if strings.HasPrefix(line, bugHeading+" ") {
			n++
		}
	}
	return n
}

// openRun checks the repos, stores the run, posts its card and starts it. The card carries Cancel, so it is
// posted only after the run exists. A failure from here on tells the thread, comments on the issue and stops.
func (i *Intake) openRun(ctx context.Context, m controllerslack.Message, product config.Project, issue domain.IntakeIssue) error {
	card := slackpost.Card{IssueKey: issue.Key, Title: issue.Title, URL: issue.URL}
	run, err := i.d.Runs.FindByRequest(ctx, m.ChannelID, m.TS)
	switch {
	case err == nil && run.CardTS != "":
		return i.setState(ctx, m, domain.IntakeDone)
	case err == nil:
		// an earlier attempt stored the run and stopped before the card
	case !errors.Is(err, domain.ErrNotFound):
		return i.failAfterIssue(ctx, m, issue, "could not look up the run", err)
	default:
		if reason := i.profileProblem(product); reason != "" {
			return i.refuse(ctx, m, issue, card, reason)
		}
		run, err = i.d.Runs.Create(ctx, domain.Run{
			IssueKey:  domain.IssueKey(issue.Key),
			Product:   product.SlackChannel,
			ChannelID: m.ChannelID,
			RequestTS: m.TS,
			ThreadTS:  m.TS,
			Phase:     domain.Phase(startPhaseKey),
		}, i.d.Now())
		if err != nil {
			return i.failAfterIssue(ctx, m, issue, "could not store the run", err)
		}
	}
	cardTS, err := i.d.Slack.Card(ctx, m.ChannelID, m.TS, card)
	if err == nil {
		err = i.d.Runs.SetCardTS(ctx, run.IssueKey, cardTS, i.d.Now())
	}
	if err != nil {
		// no card means no Cancel button: do not leave an active run nobody can see
		if endErr := i.d.Runs.End(ctx, run.IssueKey, i.d.Now()); endErr != nil {
			log.Ctx(ctx).Error().Err(endErr).Msgf("cannot end run %s after a failed card", run.IssueKey)
		}
		return i.failAfterIssue(ctx, m, issue, "could not post the card", err)
	}
	run.CardTS = cardTS
	broadcast(ctx, i.d.Channels, product.SlackChannel, fmt.Sprintf("▶️ %s %s: started. %s", issue.Key, issue.Title, issue.URL))
	if err := i.d.Slack.React(ctx, m.ChannelID, m.TS, slackpost.ReactionWorking); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot add the working reaction to request %s of run %s", m.TS, run.IssueKey)
	}
	if err := i.setState(ctx, m, domain.IntakeDone); err != nil {
		return err
	}
	if err := i.d.Starter.Start(ctx, run, product); err != nil {
		return fmt.Errorf("cannot start run %s: %w", issue.Key, err)
	}
	return nil
}

// refuse posts a card with the reason and no Cancel button and comments on the issue, which stays in Todo.
func (i *Intake) refuse(ctx context.Context, m controllerslack.Message, issue domain.IntakeIssue, card slackpost.Card, reason string) error {
	if err := i.setState(ctx, m, domain.IntakeRefused); err != nil {
		return err
	}
	card.State = "no run started: " + reason
	if _, err := i.d.Slack.Card(ctx, m.ChannelID, m.TS, card); err != nil {
		return i.failAfterIssue(ctx, m, issue, "could not post the card", err)
	}
	if err := i.d.Linear.Comment(ctx, issue.ID, "autopilot did not start a run: "+reason); err != nil {
		return fmt.Errorf("cannot comment on %s: %w", issue.Key, err)
	}
	return nil
}

func (i *Intake) setState(ctx context.Context, m controllerslack.Message, state domain.IntakeState) error {
	if err := i.d.Requests.SetState(ctx, m.ChannelID, m.TS, state, i.d.Now()); err != nil {
		return fmt.Errorf("cannot mark request %s as %s: %w", m.TS, state, err)
	}
	return nil
}

// failAfterIssue ends the work on a message whose issue exists: one plain thread line (no Cancel card), a comment
// on the issue, which stays in Todo, and a terminal row so a redelivery does nothing. It returns cause, wrapped.
func (i *Intake) failAfterIssue(ctx context.Context, m controllerslack.Message, issue domain.IntakeIssue, what string, cause error) error {
	if err := i.d.Requests.SetState(ctx, m.ChannelID, m.TS, domain.IntakeFailed, i.d.Now()); err != nil {
		log.Ctx(ctx).Error().Err(err).Msgf("cannot mark request %s in %s as failed", m.TS, m.ChannelID)
	}
	i.tell(ctx, m, fmt.Sprintf("%s was created, but %s: no run started", issue.Key, what))
	if err := i.d.Linear.Comment(ctx, issue.ID, "autopilot did not start a run: "+what); err != nil {
		log.Ctx(ctx).Error().Err(err).Msgf("cannot comment on %s", issue.Key)
	}
	return fmt.Errorf("%s for %s: %w", what, issue.Key, cause)
}

// profileProblem names the first repo that has no usable profile and why; it is empty when all are usable.
func (i *Intake) profileProblem(product config.Project) string {
	for _, repo := range product.Repos {
		dir := i.d.RepoPath(repo.Name)
		if _, err := i.d.Usable(dir, repo.ProfileOverrides); err != nil {
			return fmt.Sprintf("repo %s: %s", repo.Name, strings.ReplaceAll(err.Error(), dir, repo.Name))
		}
	}
	return ""
}

// tell posts a short line in the request's thread. A failed post is only logged: the caller returns the real error.
func (i *Intake) tell(ctx context.Context, m controllerslack.Message, text string) {
	if err := i.d.Slack.Thread(ctx, m.ChannelID, m.TS, text); err != nil {
		log.Ctx(ctx).Error().Err(err).Msgf("cannot tell request %s in %s: %s", m.TS, m.ChannelID, text)
	}
}

// mentionsSomeoneElse is true when the text mentions a user or user group other than the app.
func mentionsSomeoneElse(text, botUserID string) bool {
	for _, found := range mentionPattern.FindAllStringSubmatch(text, -1) {
		if found[1] != botUserID {
			return true
		}
	}
	return groupPattern.MatchString(text)
}

// plainText drops the app mention and turns Slack markup into plain text.
func plainText(text string) string {
	text = mentionPattern.ReplaceAllString(text, "")
	text = specialPattern.ReplaceAllString(text, "@$1")
	text = linkPattern.ReplaceAllStringFunc(text, func(s string) string {
		parts := linkPattern.FindStringSubmatch(s)
		if parts[2] != "" {
			return parts[2]
		}
		return parts[1]
	})
	return unescaper.Replace(text)
}

func titleOf(text string) string {
	for _, line := range strings.Split(plainText(text), "\n") {
		line = strings.TrimSpace(spacePattern.ReplaceAllString(line, " "))
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > maxTitleRunes {
			line = string([]rune(line)[:maxTitleRunes])
			line = strings.TrimSpace(line) + "…"
		}
		return line
	}
	return fallbackTitle
}

// descriptionOf puts the permalink first and the message after it as a quote, with angle brackets escaped,
// so the owner's markup (an open code fence, raw tags) cannot hide the link or change the page.
// attachments copies the files of the message to Linear and returns the issue section that shows them.
// A file that cannot be copied is named in the section, so the request still starts.
func (i *Intake) attachments(ctx context.Context, m controllerslack.Message) string {
	if len(m.Files) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## Attachments\n")
	for _, f := range m.Files {
		name := linkEscaper.Replace(f.Name)
		link, err := i.copyFile(ctx, f)
		switch {
		case err != nil:
			log.Ctx(ctx).Warn().Err(err).Msgf("cannot copy file %s of message %s in %s to linear", f.Name, m.TS, m.ChannelID)
			fmt.Fprintf(&b, "\n- %s: not copied from Slack, open the Slack message", name)
		case strings.HasPrefix(f.Mimetype, "image/"):
			fmt.Fprintf(&b, "\n![%s](%s)\n", name, link)
		default:
			fmt.Fprintf(&b, "\n- [%s](%s)", name, link)
		}
	}
	return b.String()
}

func (i *Intake) copyFile(ctx context.Context, f controllerslack.File) (string, error) {
	content, err := i.d.Slack.Download(ctx, f.URL)
	if err != nil {
		return "", err
	}
	contentType := f.Mimetype
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	link, err := i.d.Linear.UploadFile(ctx, linear.UploadFileData{Name: f.Name, ContentType: contentType, Content: content})
	if err != nil {
		return "", fmt.Errorf("cannot upload %s to linear: %w", f.Name, err)
	}
	return link, nil
}

// descriptionOf is the issue text of a message: where it came from, then its words. A WhatsApp or Telegram message
// has no link, so its permalink names it.
func descriptionOf(channelID, text, permalink string) string {
	source := fmt.Sprintf("Slack: %s", permalink)
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		source = permalink
	case domain.ChannelSlack:
		if _, telegram := domain.TelegramChatOf(channelID); telegram {
			source = permalink
		}
	}
	return fmt.Sprintf("%s\n\n%s", source, quoteOf(text))
}

// quoteOf is the message as a markdown quote, with angle brackets escaped.
func quoteOf(text string) string {
	body := bracketEscaper.Replace(strings.TrimSpace(plainText(text)))
	lines := strings.Split(body, "\n")
	for n, line := range lines {
		lines[n] = strings.TrimRight("> "+line, " ")
	}
	return strings.Join(lines, "\n")
}

// fromSlack reports whether a message came from a Slack channel: runs, cards and test threads live only there.
func fromSlack(m controllerslack.Message) bool {
	return domain.ChannelID(m.ChannelID).Kind() == domain.ChannelSlack
}

// channelLabel names the channel of a message for the control room: the project's Slack channel, and the transport
// when the message came from another channel.
func channelLabel(product config.Project, channelID string) string {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return fmt.Sprintf("%s (WhatsApp)", product.SlackChannel)
	case domain.ChannelSlack:
	}
	return product.SlackChannel
}

// slackChannelOf is the Slack channel id of a served project.
func (i *Intake) slackChannelOf(product config.Project) (string, error) {
	for channelID, p := range i.d.ChannelProducts {
		if p.SlackChannel == product.SlackChannel && domain.ChannelID(channelID).Kind() == domain.ChannelSlack {
			return channelID, nil
		}
	}
	return "", fmt.Errorf("project %s has no served Slack channel", product.SlackChannel)
}

// startFromChannel runs an issue that a start message of another channel names: in a new line of the project's Slack
// channel, as the control room's start verb does.
func (i *Intake) startFromChannel(ctx context.Context, m controllerslack.Message, product config.Project, issue linear.Issue) error {
	key := domain.IssueKey(issue.Key)
	_, err := i.d.Runs.FindByKey(ctx, key)
	switch {
	case err == nil:
		err = fmt.Errorf("%s has a run already", key)
	case errors.Is(err, domain.ErrNotFound):
		var channelID string
		if channelID, err = i.slackChannelOf(product); err == nil {
			line := fmt.Sprintf("▶️ %s %s: started from %s.", issue.Key, issue.Title, transportName(m.ChannelID))
			err = i.startInProduct(ctx, issue, line, m, channelID, product)
		}
	}
	if err != nil {
		i.tell(ctx, m, fmt.Sprintf("no run was started: %s", err))
		if stateErr := i.setState(ctx, m, domain.IntakeRefused); stateErr != nil {
			log.Ctx(ctx).Error().Err(stateErr).Msgf("cannot mark request %s in %s as refused", m.TS, m.ChannelID)
		}
		return fmt.Errorf("cannot start %s from %s: %w", issue.Key, m.ChannelID, err)
	}
	return i.setState(ctx, m, domain.IntakeDone)
}

// testFromChannel takes a test command of another channel: the test runs in a new line of the project's Slack channel,
// whose thread collects the bugs, and the asking channel learns where it runs.
func (i *Intake) testFromChannel(ctx context.Context, m controllerslack.Message, product config.Project, name string) error {
	req, err := i.d.Requests.Claim(ctx, m.ChannelID, m.TS, i.d.Now())
	if err != nil {
		return err
	}
	if req.State != domain.IntakeClaimed {
		return nil
	}
	repo, reason := testRepo(product, name)
	if reason != "" {
		if err := i.setState(ctx, m, domain.IntakeRefused); err != nil {
			return err
		}
		i.tell(ctx, m, fmt.Sprintf("no test started: %s", reason))
		return nil
	}
	channelID, err := i.slackChannelOf(product)
	if err != nil {
		i.tell(ctx, m, fmt.Sprintf("no test started: %s", err))
		return err
	}
	ts, err := i.d.Slack.Post(ctx, channelID, fmt.Sprintf("🧪 Test of %s asked from %s.", repo.Name, transportName(m.ChannelID)))
	if err != nil {
		i.tell(ctx, m, fmt.Sprintf("no test started: %s", err))
		return fmt.Errorf("cannot post the test line of request %s: %w", m.TS, err)
	}
	if err := i.setState(ctx, m, domain.IntakeDone); err != nil {
		return err
	}
	link, err := i.d.Slack.Permalink(ctx, channelID, ts)
	if err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot read the link of the test line %s", ts)
	}
	i.tell(ctx, m, strings.TrimSpace(fmt.Sprintf("🧪 The test of %s starts in #%s: %s", repo.Name, product.SlackChannel, link)))
	return i.startTest(ctx, controllerslack.Message{ChannelID: channelID, TS: ts}, product, repo.Name)
}

// transportName names the transport of a channel in a line.
func transportName(channelID string) string {
	switch domain.ChannelID(channelID).Kind() {
	case domain.ChannelWhatsApp:
		return "WhatsApp"
	case domain.ChannelSlack:
	}
	return "Slack"
}

// broadcast copies a general run event to the project's other channels, when the intake has them.
func broadcast(ctx context.Context, channels IBroadcast, product, text string) {
	if channels != nil {
		channels.Broadcast(ctx, product, text)
	}
}
