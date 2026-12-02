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
		"\"<one-line summary>\" \"<why it is a bug>\". Message (data): %[4]s%[5]s"
)

var (
	mentionPattern = regexp.MustCompile(`<@([A-Z0-9]+)(?:\|[^>]*)?>`)
	groupPattern   = regexp.MustCompile(`<!(?:subteam\^|here\b|channel\b|everyone\b)`)
	specialPattern = regexp.MustCompile(`<!([a-z]+)(?:\|[^>]*)?>`)
	linkPattern    = regexp.MustCompile(`<([^<>|]+)(?:\|([^<>]*))?>`)
	spacePattern   = regexp.MustCompile(`\s+`)
	// startPattern is a request that names an existing issue: start, then an issue key or a Linear issue link.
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
	SetDescription(ctx context.Context, issueID, description string) error
	Comment(ctx context.Context, issueID, body string) error
	UploadFile(ctx context.Context, d linear.UploadFileData) (string, error)
	SetState(ctx context.Context, issueID, stateID string) error
}

// ISlack is the part of the Slack poster that intake uses.
type ISlack interface {
	IReactSlack
	Permalink(ctx context.Context, channelID, ts string) (string, error)
	Download(ctx context.Context, url string) ([]byte, error)
	Thread(ctx context.Context, channelID, threadTS, text string) error
	Card(ctx context.Context, channelID, threadTS string, c slackpost.Card) (string, error)
	BugCard(ctx context.Context, channelID string, c slackpost.BugCard) (string, error)
	CloseBugCard(ctx context.Context, channelID, ts, text, state string) error
}

// IRunStore is the part of the run store that intake uses.
type IRunStore interface {
	Create(ctx context.Context, run domain.Run, now time.Time) (domain.Run, error)
	FindByRequest(ctx context.Context, channelID, requestTS string) (domain.Run, error)
	SetCardTS(ctx context.Context, key domain.IssueKey, cardTS string, now time.Time) error
	End(ctx context.Context, key domain.IssueKey, now time.Time) error
}

// IRequestStore is the durable record of the messages intake took.
type IRequestStore interface {
	Claim(ctx context.Context, channelID, requestTS string, now time.Time) (domain.IntakeRequest, error)
	ClaimTest(ctx context.Context, channelID, requestTS, repo string, now time.Time) (domain.IntakeRequest, error)
	Find(ctx context.Context, channelID, requestTS string) (domain.IntakeRequest, error)
	SetIssue(ctx context.Context, channelID, requestTS string, issue domain.IntakeIssue, now time.Time) error
	SetState(ctx context.Context, channelID, requestTS string, state domain.IntakeState, now time.Time) error
}

// IRunStarter starts a stored run: worktrees and the run session.
type IRunStarter interface {
	Start(ctx context.Context, run domain.Run, product config.Project) error
	Revive(ctx context.Context, run domain.Run, product config.Project) (bool, error)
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

// IControlSessions types a line into the control room session.
type IControlSessions interface {
	SessionByName(ctx context.Context, workspace, name string) (string, error)
	Type(ctx context.Context, sessionID, text string) error
}

// IThreadReplies takes the owner's replies in a run's thread.
type IThreadReplies interface {
	ThreadReply(ctx context.Context, m controllerslack.Message) error
}

type IntakeData struct {
	// BotUserID is the Slack user id of the app; a mention of it does not stop a request.
	BotUserID       string
	Registry        config.Registry
	ChannelProducts map[string]config.Project
	RepoPath        func(repo string) string
	Linear          ILinear
	Slack           ISlack
	Runs            IRunStore
	Requests        IRequestStore
	Starter         IRunStarter
	Replies         IThreadReplies
	Tests           IMainTests
	Usable          UsableFunc
	// AgtermWorkspace holds the control room session, which decides what each reply of a test thread is.
	AgtermWorkspace string
	Sessions        IControlSessions
	// FilesDir keeps the files of a test thread reply while the control room reads it.
	FilesDir string
	Now      func() time.Time
}

// Intake turns an owner's top-level message into an issue, a card and a run. A test command starts the default
// branch of a repo instead; the control room answers each reply in its thread, or adds it to the thread's bug issue,
// until the owner replies fix.
type Intake struct {
	d IntakeData

	mu      sync.Mutex
	claimed map[string]bool
	// testMu takes the replies of test threads one at a time, so two quick bugs make one issue.
	testMu sync.Mutex
	// openReplies are the test thread replies the control room has not answered or filed yet, by reply id.
	openReplies map[int64]openReply
}

type openReply struct {
	msg controllerslack.Message
	// dir holds the files of the reply; it is empty when the reply has none.
	dir string
}

func NewIntake(d IntakeData) *Intake {
	return &Intake{d: d, claimed: map[string]bool{}, openReplies: map[int64]openReply{}}
}

// ThreadReply takes an owner's thread reply. A retry reply revives an active run whose session is not live; any
// other reply, and a retry while the session lives, goes to the asks.
func (i *Intake) ThreadReply(ctx context.Context, m controllerslack.Message) error {
	if handled, err := i.testReply(ctx, m); err != nil || handled {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(plainText(m.Text)), retryReply) {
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
// The message is claimed in the store before the issue exists, and every later step records its result on that row,
// so a redelivery, even after a restart, resumes the work or stops; it never creates a second issue.
// Before the issue exists it checks the Linear project and the repo folders of the product; a missing part gets
// one thread reply that names it, and no issue.
func (i *Intake) NewRequest(ctx context.Context, m controllerslack.Message) error {
	product, ok := i.d.ChannelProducts[m.ChannelID]
	if !ok || m.ThreadTS != "" || mentionsSomeoneElse(m.Text, i.d.BotUserID) {
		return nil
	}
	if repo, ok := testCommand(m.Text, product); ok {
		return i.startTest(ctx, m, product, repo)
	}
	key := m.ChannelID + "|" + m.TS
	if !i.begin(key) {
		return nil
	}
	defer i.end(key)
	req, err := i.d.Requests.Claim(ctx, m.ChannelID, m.TS, i.d.Now())
	if err != nil {
		return err
	}
	if req.State.Terminal() {
		return nil
	}
	if req.Issue.Key == "" {
		report := InspectProduct(ctx, i.d.Linear, i.d.RepoPath, product)
		if err := report.Err(); err != nil {
			return i.productMissing(ctx, m, err)
		}
		issue, handled, err := i.requestIssue(ctx, m, product, report)
		if handled || err != nil {
			return err
		}
		req.Issue = domain.IntakeIssue{ID: issue.ID, Key: issue.Key, Title: issue.Title, URL: issue.URL}
		if err := i.d.Requests.SetIssue(ctx, m.ChannelID, m.TS, req.Issue, i.d.Now()); err != nil {
			return i.failAfterIssue(ctx, m, req.Issue, "could not record the request", err)
		}
	}
	return i.openRun(ctx, m, product, req.Issue)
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

// requestIssue is the issue of a new request: the existing issue that a start request names, else a new issue.
// handled is true when the request was refused and told in the thread.
func (i *Intake) requestIssue(ctx context.Context, m controllerslack.Message, product config.Project, report ProductReport) (linear.Issue, bool, error) {
	if key, ok := linkedIssueKey(m.Text, product.LinearTeam); ok {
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
	permalink, err := i.d.Slack.Permalink(ctx, m.ChannelID, m.TS)
	if err != nil {
		i.tell(ctx, m, issueFailedText)
		return linear.Issue{}, false, err
	}
	issue, err := i.createIssue(ctx, report, titleOf(m.Text), descriptionOf(m.Text, permalink)+i.attachments(ctx, m))
	if err != nil {
		i.tell(ctx, m, issueFailedText)
		return linear.Issue{}, false, err
	}
	return issue, false, nil
}

// linkedIssueKey reads a request that is only `start` and one issue of the product's team, as a key or a Linear
// issue link. It returns the key in upper case.
func linkedIssueKey(text, team string) (string, bool) {
	line := strings.TrimSpace(spacePattern.ReplaceAllString(plainText(text), " "))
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
	if req.TestRepo != c.Repo || req.State != domain.IntakeRefused {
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
	if !started {
		return nil
	}
	return i.setState(ctx, thread, domain.IntakeTesting)
}

// testReply takes a reply in the thread of a test command whose bugs are not in work yet: fix starts a run on the
// bug issue in this thread, any other reply goes to the control room. It reports false for any other thread.
func (i *Intake) testReply(ctx context.Context, m controllerslack.Message) (bool, error) {
	product, ok := i.d.ChannelProducts[m.ChannelID]
	if !ok {
		return false, nil
	}
	i.testMu.Lock()
	defer i.testMu.Unlock()
	req, err := i.d.Requests.Find(ctx, m.ChannelID, m.ThreadTS)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot find the request of thread %s: %w", m.ThreadTS, err)
	}
	if req.TestRepo == "" || req.State.Terminal() {
		return false, nil
	}
	if strings.EqualFold(strings.TrimSpace(plainText(m.Text)), fixReply) {
		return true, i.fix(ctx, m, product, req)
	}
	return true, i.handOver(ctx, m, req)
}

// handOver types the reply into the control room session, which answers a question with AnswerTestReply or files
// a bug with FileTestBug. The service has no model to tell the two apart.
func (i *Intake) handOver(ctx context.Context, m controllerslack.Message, req domain.IntakeRequest) error {
	id := i.d.Now().UnixMilli()
	for {
		if _, taken := i.openReplies[id]; !taken {
			break
		}
		id++
	}
	files, dir := i.saveFiles(ctx, id, m)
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
	line := fmt.Sprintf(testReplyLine, id, req.TestRepo, issue, text, attached)
	control, err := i.d.Sessions.SessionByName(ctx, i.d.AgtermWorkspace, controlSession)
	if err == nil {
		err = i.d.Sessions.Type(ctx, control, line)
	}
	if err == nil {
		err = i.d.Sessions.Type(ctx, control, "\r")
	}
	if err != nil {
		i.closeReply(ctx, id)
		i.tell(ctx, controllerslack.Message{ChannelID: m.ChannelID, TS: m.ThreadTS},
			fmt.Sprintf("Could not pass this reply to the control room, so nothing was filed: %s. Reply again when auto main runs.", err))
		return fmt.Errorf("cannot hand reply %s of test thread %s to the control room: %w", m.TS, m.ThreadTS, err)
	}
	return nil
}

// saveFiles copies the files of a reply into its own folder, so the control room can read them. A file that cannot
// be copied is left out.
func (i *Intake) saveFiles(ctx context.Context, id int64, m controllerslack.Message) ([]string, string) {
	if len(m.Files) == 0 {
		return nil, ""
	}
	dir := filepath.Join(i.d.FilesDir, strconv.FormatInt(id, 10))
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
	i.testMu.Lock()
	defer i.testMu.Unlock()
	reply, ok := i.openReplies[id]
	if !ok {
		return fmt.Errorf("test reply %d is not open: %w", id, domain.ErrNotFound)
	}
	if err := i.d.Slack.Thread(ctx, reply.msg.ChannelID, reply.msg.ThreadTS, answer); err != nil {
		return fmt.Errorf("cannot post the answer to test reply %d: %w", id, err)
	}
	i.closeReply(ctx, id)
	return nil
}

// FileTestBug adds a test thread reply that the control room found to be a bug to the thread's bug issue, and says
// in the thread why it is a bug.
func (i *Intake) FileTestBug(ctx context.Context, id int64, summary, why string) error {
	summary = strings.TrimRight(strings.TrimSpace(summary), ". ")
	why = strings.TrimRight(strings.TrimSpace(why), ". ")
	if summary == "" || why == "" {
		return errors.New("the summary or the reason is empty")
	}
	i.testMu.Lock()
	defer i.testMu.Unlock()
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
	if req.State.Terminal() {
		return fmt.Errorf("the bugs of the thread of test reply %d are in work already, so no bug can be added: answer it instead", id)
	}
	if err := i.addBug(ctx, reply.msg, product, req, slackpost.BugCard{Summary: summary, Why: why}); err != nil {
		return err
	}
	i.closeReply(ctx, id)
	return nil
}

// fix stops the test of the thread and starts a run on its bug issue, in the same thread.
func (i *Intake) fix(ctx context.Context, m controllerslack.Message, product config.Project, req domain.IntakeRequest) error {
	thread := controllerslack.Message{ChannelID: m.ChannelID, TS: m.ThreadTS}
	if req.Issue.Key == "" {
		i.tell(ctx, thread, "No bug yet. Reply with a bug first, then reply fix.")
		return nil
	}
	if _, err := i.d.Tests.StopMain(ctx, m.ChannelID, m.ThreadTS, req.TestRepo); err != nil {
		if errors.Is(err, ErrTestStarting) {
			i.tell(ctx, thread, "The test is still starting. Press Fix when it is up or has failed.")
			return nil
		}
		i.tell(ctx, thread, fmt.Sprintf("Could not stop the test of %s, so no run started: %s", req.TestRepo, err))
		return fmt.Errorf("cannot stop the test of thread %s: %w", m.ThreadTS, err)
	}
	return i.openRun(ctx, thread, product, req.Issue)
}

// addBug adds one bug of the owner to the bug issue of the thread: the first bug creates the issue, each later one
// is appended to its description, so the run that fixes them reads every bug. The thread gets a card with the
// summary, the reason it is a bug, and the Fix and Cancel buttons of the issue.
func (i *Intake) addBug(ctx context.Context, m controllerslack.Message, product config.Project, req domain.IntakeRequest, card slackpost.BugCard) error {
	thread := controllerslack.Message{ChannelID: m.ChannelID, TS: m.ThreadTS}
	permalink, err := i.d.Slack.Permalink(ctx, m.ChannelID, m.TS)
	if err != nil {
		i.tell(ctx, thread, "could not add the bug")
		return fmt.Errorf("cannot link bug %s: %w", m.TS, err)
	}
	bug := descriptionOf(m.Text, permalink) + i.attachments(ctx, m)
	issue := req.Issue
	card.Number = 1
	if issue.Key == "" {
		issue, err = i.createBugIssue(ctx, thread, product, req.TestRepo, bug)
		if err != nil {
			return err
		}
	} else {
		current, err := i.d.Linear.IssueByKey(ctx, issue.Key)
		if err == nil {
			card.Number = bugCount(current.Description) + 1
			description := fmt.Sprintf("%s\n\n%s %d\n\n%s", strings.TrimRight(current.Description, "\n"), bugHeading, card.Number, bug)
			err = i.d.Linear.SetDescription(ctx, issue.ID, description)
		}
		if err != nil {
			i.tell(ctx, thread, fmt.Sprintf("could not add the bug to %s", issue.Key))
			return fmt.Errorf("cannot add bug %s to %s: %w", m.TS, issue.Key, err)
		}
	}
	if err := i.d.Slack.React(ctx, m.ChannelID, m.TS, slackpost.ReactionSeen); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msgf("cannot mark bug %s in thread %s as seen", m.TS, m.ThreadTS)
	}
	card.IssueKey, card.URL, card.ThreadTS = issue.Key, issue.URL, m.ThreadTS
	if _, err := i.d.Slack.BugCard(ctx, m.ChannelID, card); err != nil {
		log.Ctx(ctx).Error().Err(err).Msgf("cannot post the card of bug %d of %s", card.Number, issue.Key)
		i.tell(ctx, thread, fmt.Sprintf("Bug %d added to %s: %s. Why it is a bug: %s. The card with the buttons could not be posted: reply fix to start the work.",
			card.Number, issue.Key, card.Summary, card.Why))
	}
	return nil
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
		return i.closeBugCard(ctx, c, stale)
	}
	if err := i.fix(ctx, controllerslack.Message{ChannelID: c.ChannelID, ThreadTS: c.ThreadTS}, product, req); err != nil {
		return err
	}
	req, err = i.d.Requests.Find(ctx, c.ChannelID, c.ThreadTS)
	if err != nil {
		return fmt.Errorf("cannot find the request of thread %s: %w", c.ThreadTS, err)
	}
	if !req.State.Terminal() {
		return nil
	}
	return i.closeBugCard(ctx, c, fmt.Sprintf("Fix started: the run of %s works in this thread.", c.IssueKey))
}

// CancelBugs takes a click on Cancel of a bug card: it cancels the thread's bug issue in Linear, so the next bug
// starts a new issue. The test keeps running.
func (i *Intake) CancelBugs(ctx context.Context, c controllerslack.BugClick) error {
	i.testMu.Lock()
	defer i.testMu.Unlock()
	product, _, stale, err := i.bugThread(ctx, c)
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

func descriptionOf(text, permalink string) string {
	body := bracketEscaper.Replace(strings.TrimSpace(plainText(text)))
	lines := strings.Split(body, "\n")
	for n, line := range lines {
		lines[n] = strings.TrimRight("> "+line, " ")
	}
	return fmt.Sprintf("Slack: %s\n\n%s", permalink, strings.Join(lines, "\n"))
}
