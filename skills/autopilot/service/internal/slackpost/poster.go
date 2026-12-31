package slackpost

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/slack-go/slack"
)

const (
	CancelAction   = "cancel-run"
	MergeAction    = "merge-pr"
	TestAction     = "test-pr"
	StopTestAction = "stop-test"
	// StopMainTestAction stops the default branch test that a test command started.
	StopMainTestAction = "stop-main-test"
	// ReplaceTestAction and ReplaceMainTestAction stop the test that holds the device and start the PR test or the
	// default branch test that found the device busy.
	ReplaceTestAction     = "replace-test"
	ReplaceMainTestAction = "replace-main-test"
	// StartMainTestAction starts the default branch test of a repo in the thread of a run that is live.
	StartMainTestAction = "start-main-test"
	// FixBugsAction and CancelBugsAction act on the bug issue of a test thread.
	FixBugsAction    = "fix-bugs"
	CancelBugsAction = "cancel-bugs"
	// BoardMergeAction, BoardStopTestAction and BoardStopMainTestAction are the buttons of a status board. They do
	// what the card buttons do, but a click closes its row of the board, never redraws the board as a card.
	BoardMergeAction        = "board-merge-pr"
	BoardStopTestAction     = "board-stop-test"
	BoardStopMainTestAction = "board-stop-main-test"
	// LocalReviewApproveAction and LocalReviewChangesAction decide a local document review; their value is
	// "<issue key> <review id>".
	LocalReviewApproveAction = "local-review-approve"
	LocalReviewChangesAction = "local-review-changes"
	// maxBlocks is the count of blocks Slack takes in one message.
	maxBlocks = 50

	ReactionWorking = "hourglass_flowing_sand"
	ReactionDone    = "white_check_mark"
	ReactionSeen    = "eyes"
	ReactionStuck   = "x"
	// ReactionTesting is on the first message of a thread while its test is open.
	ReactionTesting = "test_tube"

	cancelButtonText = "Cancel"
	reviewAction     = "review-pr"
	reviewButtonText = "Review"
	mergeButtonText  = "Merge"
	testButtonText   = "Test"
	stopTestText     = "Stop test"
	replaceTestText  = "Stop it and start this test"
	openAppAction    = "open-test-app"
	openAppText      = "Open app"
	fixButtonText    = "Fix"
	approveButtonText  = "Approve"
	requestChangesText = "Request changes"
	channelPageSize  = 200
)

var (
	escaper    = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	unescaper  = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
	urlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "|", "%7C", " ", "%20", "\t", "%09", "\n", "%0A", "\r", "%0D")
)

// Escape makes text safe for Slack mrkdwn: it cannot form a link, mention or channel ping.
func Escape(s string) string {
	return escaper.Replace(s)
}

// Card is the message that shows one run: the issue, and a Cancel button while the run is active.
type Card struct {
	IssueKey string
	Title    string
	URL      string
	// State, when set, replaces the Cancel button with this line.
	State string
}

type Poster struct {
	api *slack.Client
	gate ICardCloseGate
}

func NewPoster(api *slack.Client) *Poster {
	return &Poster{api: api}
}

// Thread posts one line of text; an empty threadTS posts to the channel itself.
func (p *Poster) Thread(ctx context.Context, channelID, threadTS, text string) error {
	opts := []slack.MsgOption{slack.MsgOptionText(Escape(text), false), slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl()}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	if _, _, err := p.api.PostMessageContext(ctx, channelID, opts...); err != nil {
		return fmt.Errorf("cannot post text to slack channel %s: %w", channelID, err)
	}
	return nil
}

// ReviewCard is a local review message with Approve and Request changes buttons. State, when set, replaces the
// buttons.
type ReviewCard struct {
	IssueKey string
	ReviewID string
	Text     string
	State    string
}

// ReviewCard posts a local review message to a run thread and returns its ts.
func (p *Poster) ReviewCard(ctx context.Context, channelID, threadTS string, c ReviewCard) (string, error) {
	_, ts, err := p.api.PostMessageContext(ctx, channelID,
		slack.MsgOptionText(Escape(c.Text), false),
		slack.MsgOptionBlocks(reviewCardBlocks(c)...),
		slack.MsgOptionTS(threadTS),
		slack.MsgOptionDisableLinkUnfurl(),
		slack.MsgOptionDisableMediaUnfurl(),
	)
	if err != nil {
		return "", fmt.Errorf("cannot post the review of %s to slack: %w", c.IssueKey, err)
	}
	return ts, nil
}

func reviewCardBlocks(c ReviewCard) []slack.Block {
	section := slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, Escape(c.Text), false, false), nil, nil)
	if c.State != "" {
		return []slack.Block{section, slack.NewContextBlock("card-closed", slack.NewTextBlockObject(slack.PlainTextType, c.State, false, false))}
	}
	value := fmt.Sprintf("%s %s", c.IssueKey, c.ReviewID)
	return []slack.Block{section, slack.NewActionBlock("local-review",
		slack.NewButtonBlockElement(LocalReviewApproveAction, value,
			slack.NewTextBlockObject(slack.PlainTextType, approveButtonText, false, false)).WithStyle(slack.StylePrimary),
		slack.NewButtonBlockElement(LocalReviewChangesAction, value,
			slack.NewTextBlockObject(slack.PlainTextType, requestChangesText, false, false)),
	)}
}

// LiveCard is the live line of a run, with one Test button for each repo of the run that has a test.
type LiveCard struct {
	ThreadTS string
	Text     string
	// TestRepos get a Test button each; its value is "<thread ts> <repo>".
	TestRepos []string
}

// LiveCard posts the live line of a run to its thread; with no test repo it is plain text.
func (p *Poster) LiveCard(ctx context.Context, channelID string, c LiveCard) error {
	if len(c.TestRepos) == 0 {
		return p.Thread(ctx, channelID, c.ThreadTS, c.Text)
	}
	buttons := make([]slack.BlockElement, 0, len(c.TestRepos))
	for _, repo := range c.TestRepos {
		label := testButtonText
		if len(c.TestRepos) > 1 {
			label = fmt.Sprintf("%s %s", testButtonText, repo)
		}
		buttons = append(buttons, slack.NewButtonBlockElement(StartMainTestAction, fmt.Sprintf("%s %s", c.ThreadTS, repo),
			slack.NewTextBlockObject(slack.PlainTextType, label, false, false)).WithStyle(slack.StylePrimary))
	}
	if _, _, err := p.api.PostMessageContext(ctx, channelID,
		slack.MsgOptionText(Escape(c.Text), false),
		slack.MsgOptionBlocks(
			slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, Escape(c.Text), false, false), nil, nil),
			slack.NewActionBlock("live-actions", buttons...),
		),
		slack.MsgOptionDisableLinkUnfurl(),
		slack.MsgOptionDisableMediaUnfurl(),
		slack.MsgOptionTS(c.ThreadTS),
	); err != nil {
		return fmt.Errorf("cannot post the live line to thread %s: %w", c.ThreadTS, err)
	}
	return nil
}

// Post posts one line of text to the channel itself and returns its ts, so it can start a thread.
func (p *Poster) Post(ctx context.Context, channelID, text string) (string, error) {
	_, ts, err := p.api.PostMessageContext(ctx, channelID, slack.MsgOptionText(Escape(text), false),
		slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl())
	if err != nil {
		return "", fmt.Errorf("cannot post text to slack channel %s: %w", channelID, err)
	}
	return ts, nil
}

// Mention posts one line of text in a thread that starts with an @mention of the user.
func (p *Poster) Mention(ctx context.Context, channelID, threadTS, userID, text string) error {
	line := fmt.Sprintf("<@%s> %s", userID, Escape(text))
	opts := []slack.MsgOption{slack.MsgOptionText(line, false), slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl(), slack.MsgOptionTS(threadTS)}
	if _, _, err := p.api.PostMessageContext(ctx, channelID, opts...); err != nil {
		return fmt.Errorf("cannot post mention to slack channel %s: %w", channelID, err)
	}
	return nil
}

// PRCard is the post of an open pull request: the text, a Review link to the PR's files, a Merge button, and a
// Test button when the repo can be tried before the merge.
type PRCard struct {
	IssueKey string
	PRURL    string
	// Repo is the repo of the PR; the Stop test button names it.
	Repo string
	// UserID, when set, is mentioned at the start of the text.
	UserID string
	Text   string
	// TestURL, when set, adds a Test button: its click opens this page and starts the test of the PR.
	TestURL string
	// TestApp, when set, is the address of the running test of the PR: an Open app link and a Stop test button
	// take the place of the Test button.
	TestApp string
	// State, when set, replaces the buttons with this small line.
	State string
}

// PRCard posts the PR card in a thread and returns its ts.
func (p *Poster) PRCard(ctx context.Context, channelID, threadTS string, c PRCard) (string, error) {
	blocks, err := prCardBlocks(c)
	if err != nil {
		return "", fmt.Errorf("cannot build the PR card of %s: %w", c.IssueKey, err)
	}
	opts := []slack.MsgOption{
		slack.MsgOptionText(prCardFallback(c), false),
		slack.MsgOptionBlocks(blocks...),
		slack.MsgOptionDisableLinkUnfurl(),
		slack.MsgOptionDisableMediaUnfurl(),
		slack.MsgOptionTS(threadTS),
	}
	_, ts, err := p.api.PostMessageContext(ctx, channelID, opts...)
	if err != nil {
		return "", fmt.Errorf("cannot post the PR card of %s to slack: %w", c.IssueKey, err)
	}
	return ts, nil
}

// UpdatePRCard redraws a posted PR card, for example with a State and no buttons.
func (p *Poster) UpdatePRCard(ctx context.Context, channelID, ts string, c PRCard) error {
	blocks, err := prCardBlocks(c)
	if err != nil {
		return fmt.Errorf("cannot build the PR card of %s: %w", c.IssueKey, err)
	}
	if _, _, _, err := p.api.UpdateMessageContext(ctx, channelID, ts,
		slack.MsgOptionText(prCardFallback(c), false),
		slack.MsgOptionBlocks(blocks...),
	); err != nil {
		return fmt.Errorf("cannot update the PR card of %s in slack: %w", c.IssueKey, err)
	}
	return nil
}

func prCardLine(c PRCard) string {
	line := Escape(c.Text)
	if c.UserID != "" {
		line = fmt.Sprintf("<@%s> %s", c.UserID, line)
	}
	return line
}

func prCardFallback(c PRCard) string {
	line := prCardLine(c)
	if utf8.RuneCountInString(line) <= 4000 {
		return line
	}
	return fmt.Sprintf("PR card. %s Full acceptance checklist in the message blocks.", Escape(c.State))
}

func prCardBlocks(c PRCard) ([]slack.Block, error) {
	const sectionLimit = 3000
	const messageLimit = 40000
	text := []rune(prCardLine(c))
	if len(text) > messageLimit {
		return nil, fmt.Errorf("escaped PR card text exceeds Slack's %d-character single-message limit", messageLimit)
	}
	blocks := make([]slack.Block, 0, len(text)/sectionLimit+2)
	for len(text) > 0 {
		end := min(len(text), sectionLimit)
		if end < len(text) {
			for i := end - 1; i >= 0 && text[i] != ';'; i-- {
				if text[i] == '&' {
					end = i
					break
				}
			}
		}
		if len(blocks) >= maxBlocks-1 {
			return nil, fmt.Errorf("PR card text exceeds Slack's %d-block message limit with its controls", maxBlocks)
		}
		blocks = append(blocks, slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, string(text[:end]), false, false), nil, nil))
		text = text[end:]
	}
	if c.State != "" {
		if utf8.RuneCountInString(c.State) > sectionLimit {
			return nil, fmt.Errorf("PR card state exceeds Slack's %d-character text limit", sectionLimit)
		}
		return append(blocks, slack.NewContextBlock("pr-state", slack.NewTextBlockObject(slack.PlainTextType, c.State, false, false))), nil
	}
	value := fmt.Sprintf("%s %s", c.IssueKey, c.PRURL)
	buttons := []slack.BlockElement{
		slack.NewButtonBlockElement(reviewAction, c.IssueKey,
			slack.NewTextBlockObject(slack.PlainTextType, reviewButtonText, false, false)).WithURL(fmt.Sprintf("%s/files", c.PRURL)),
		slack.NewButtonBlockElement(MergeAction, value,
			slack.NewTextBlockObject(slack.PlainTextType, mergeButtonText, false, false)).WithStyle(slack.StylePrimary),
	}
	switch {
	case c.TestApp != "":
		buttons = append(buttons,
			slack.NewButtonBlockElement(openAppAction, c.IssueKey,
				slack.NewTextBlockObject(slack.PlainTextType, openAppText, false, false)).WithURL(c.TestApp),
			slack.NewButtonBlockElement(StopTestAction, fmt.Sprintf("%s %s", c.IssueKey, c.Repo),
				slack.NewTextBlockObject(slack.PlainTextType, stopTestText, false, false)).WithStyle(slack.StyleDanger))
	case c.TestURL != "":
		// a link button still sends its click to the service, which starts the test the opened page waits for
		buttons = append(buttons, slack.NewButtonBlockElement(TestAction, value,
			slack.NewTextBlockObject(slack.PlainTextType, testButtonText, false, false)).WithURL(c.TestURL))
	}
	return append(blocks, slack.NewActionBlock("pr-actions", buttons...)), nil
}

// TestCard is the post of a running default branch test: the text, an Open app link and a Stop test button.
type TestCard struct {
	// ThreadTS is the thread of the test command; the Stop test button names it.
	ThreadTS string
	Repo     string
	Text     string
	AppURL   string
	// State, when set, replaces the buttons with this small line.
	State string
	// TestThreadTS is the thread of the running test that Stop test stops, when the card is shown again in another
	// thread; empty is ThreadTS.
	TestThreadTS string
}

// TestCard posts the card of a default branch test in its thread and returns its ts.
func (p *Poster) TestCard(ctx context.Context, channelID string, c TestCard) (string, error) {
	_, ts, err := p.api.PostMessageContext(ctx, channelID,
		slack.MsgOptionText(Escape(c.Text), false),
		slack.MsgOptionBlocks(testCardBlocks(c)...),
		slack.MsgOptionDisableLinkUnfurl(),
		slack.MsgOptionDisableMediaUnfurl(),
		slack.MsgOptionTS(c.ThreadTS),
	)
	if err != nil {
		return "", fmt.Errorf("cannot post the test card of %s to slack: %w", c.Repo, err)
	}
	return ts, nil
}

// UpdateTestCard redraws a posted test card, for example with a State and no buttons.
func (p *Poster) UpdateTestCard(ctx context.Context, channelID, ts string, c TestCard) error {
	if _, _, _, err := p.api.UpdateMessageContext(ctx, channelID, ts,
		slack.MsgOptionText(Escape(c.Text), false),
		slack.MsgOptionBlocks(testCardBlocks(c)...),
	); err != nil {
		return fmt.Errorf("cannot update the test card of %s in slack: %w", c.Repo, err)
	}
	return nil
}

// CloseTestCard redraws a clicked test card from its plain text, with state in place of the buttons.
func (p *Poster) CloseTestCard(ctx context.Context, channelID, ts, text, state string) error {
	return p.UpdateTestCard(ctx, channelID, ts, TestCard{Text: unescaper.Replace(text), State: state})
}

func testCardBlocks(c TestCard) []slack.Block {
	section := slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, Escape(c.Text), false, false), nil, nil)
	if c.State != "" {
		return []slack.Block{section, slack.NewContextBlock("test-state", slack.NewTextBlockObject(slack.PlainTextType, c.State, false, false))}
	}
	return []slack.Block{section, slack.NewActionBlock("test-actions",
		slack.NewButtonBlockElement(openAppAction, c.Repo,
			slack.NewTextBlockObject(slack.PlainTextType, openAppText, false, false)).WithURL(c.AppURL),
		slack.NewButtonBlockElement(StopMainTestAction, fmt.Sprintf("%s %s", cmp.Or(c.TestThreadTS, c.ThreadTS), c.Repo),
			slack.NewTextBlockObject(slack.PlainTextType, stopTestText, false, false)).WithStyle(slack.StyleDanger),
	)}
}

// BusyCard tells in a thread that another test holds the device, with a button that stops that test and starts
// this one.
type BusyCard struct {
	ThreadTS string
	Text     string
	// Action and Value make the button: ReplaceTestAction with "<issue key> <PR URL>", or ReplaceMainTestAction with
	// "<thread ts> <repo>".
	Action string
	Value  string
}

// BusyCard posts the card of a test that found the device busy in its thread.
func (p *Poster) BusyCard(ctx context.Context, channelID string, c BusyCard) error {
	if _, _, err := p.api.PostMessageContext(ctx, channelID,
		slack.MsgOptionText(Escape(c.Text), false),
		slack.MsgOptionBlocks(
			slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, Escape(c.Text), false, false), nil, nil),
			slack.NewActionBlock("busy-actions",
				slack.NewButtonBlockElement(c.Action, c.Value,
					slack.NewTextBlockObject(slack.PlainTextType, replaceTestText, false, false)).WithStyle(slack.StyleDanger)),
		),
		slack.MsgOptionDisableLinkUnfurl(),
		slack.MsgOptionDisableMediaUnfurl(),
		slack.MsgOptionTS(c.ThreadTS),
	); err != nil {
		return fmt.Errorf("cannot post the busy card to thread %s: %w", c.ThreadTS, err)
	}
	return nil
}

// React adds a reaction to a message; a reaction that is there already counts as added.
func (p *Poster) React(ctx context.Context, channelID, ts, name string) error {
	err := p.api.AddReactionContext(ctx, name, slack.NewRefToMessage(channelID, ts))
	if err != nil && ErrorCode(err) != "already_reacted" {
		return fmt.Errorf("cannot add reaction %s to %s in %s: %w", name, ts, channelID, err)
	}
	return nil
}

// Unreact removes a reaction of the bot from a message; a reaction that is not there counts as removed.
func (p *Poster) Unreact(ctx context.Context, channelID, ts, name string) error {
	err := p.api.RemoveReactionContext(ctx, name, slack.NewRefToMessage(channelID, ts))
	if err != nil && ErrorCode(err) != "no_reaction" {
		return fmt.Errorf("cannot remove reaction %s from %s in %s: %w", name, ts, channelID, err)
	}
	return nil
}

// errNoMessage is the answer of Message for a ts that the channel does not hold.
var errNoMessage = errors.New("no such message")

// Permalink returns the link of a message.
func (p *Poster) Permalink(ctx context.Context, channelID, ts string) (string, error) {
	link, err := p.api.GetPermalinkContext(ctx, &slack.PermalinkParameters{Channel: channelID, Ts: ts})
	if err != nil {
		return "", fmt.Errorf("cannot get slack permalink of %s in %s: %w", ts, channelID, err)
	}
	return link, nil
}

// Message returns the text and the author of one top-level message.
func (p *Poster) Message(ctx context.Context, channelID, ts string) (Message, error) {
	resp, err := p.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
		ChannelID: channelID, Latest: ts, Oldest: ts, Inclusive: true, Limit: 1,
	})
	if err != nil {
		return Message{}, fmt.Errorf("cannot read slack message %s in %s: %w", ts, channelID, err)
	}
	return findMessage(resp.Messages, channelID, ts)
}

// Reply returns the text and the author of one reply in a thread.
func (p *Poster) Reply(ctx context.Context, channelID, threadTS, ts string) (Message, error) {
	found, _, _, err := p.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
		ChannelID: channelID, Timestamp: threadTS, Latest: ts, Oldest: ts, Inclusive: true,
	})
	if err != nil {
		return Message{}, fmt.Errorf("cannot read slack reply %s in thread %s of %s: %w", ts, threadTS, channelID, err)
	}
	return findMessage(found, channelID, ts)
}

func findMessage(messages []slack.Message, channelID, ts string) (Message, error) {
	for _, m := range messages {
		if m.Timestamp == ts {
			return sent(m), nil
		}
	}
	return Message{}, fmt.Errorf("cannot read slack message %s in %s: %w", ts, channelID, errNoMessage)
}

func sent(m slack.Message) Message {
	out := Message{Text: m.Text, UserID: m.User, BotID: m.BotID, ThreadTS: m.ThreadTimestamp}
	for _, f := range m.Files {
		out.Files = append(out.Files, File{Name: f.Name, Mimetype: f.Mimetype, URL: f.URLPrivateDownload})
	}
	return out
}

// Message is a channel message that Poster.Message read back.
type Message struct {
	Text     string
	UserID   string
	BotID    string
	ThreadTS string
	Files    []File
}

// File is a file attached to a Message.
type File struct {
	Name     string
	Mimetype string
	URL      string
}

// Download reads a file attached to a message. Without the files:read scope Slack answers with its
// login page, so an HTML answer is an error.
func (p *Poster) Download(ctx context.Context, url string) ([]byte, error) {
	var buf bytes.Buffer
	if err := p.api.GetFileContext(ctx, url, &buf); err != nil {
		return nil, fmt.Errorf("cannot download slack file %s: %w", url, err)
	}
	if strings.HasPrefix(http.DetectContentType(buf.Bytes()), "text/html") {
		return nil, fmt.Errorf("cannot download slack file %s: slack answered with a page, the bot token needs the files:read scope", url)
	}
	return buf.Bytes(), nil
}

// Audio uploads an audio file into a thread; it needs the files:write scope.
func (p *Poster) Audio(ctx context.Context, channelID, threadTS, name string, content []byte) error {
	_, err := p.api.UploadFileContext(ctx, slack.UploadFileParameters{
		Reader:          bytes.NewReader(content),
		FileSize:        len(content),
		Filename:        name,
		Title:           name,
		Channel:         channelID,
		ThreadTimestamp: threadTS,
	})
	if err != nil {
		return fmt.Errorf("cannot upload %s to slack channel %s: %w", name, channelID, err)
	}
	return nil
}

// Card posts the run card and returns its ts; an empty threadTS posts to the channel itself.
func (p *Poster) Card(ctx context.Context, channelID, threadTS string, c Card) (string, error) {
	opts := []slack.MsgOption{
		slack.MsgOptionText(Escape(cardText(c)), false),
		slack.MsgOptionBlocks(cardBlocks(c)...),
		slack.MsgOptionDisableLinkUnfurl(),
		slack.MsgOptionDisableMediaUnfurl(),
	}
	if threadTS != "" {
		opts = append(opts, slack.MsgOptionTS(threadTS))
	}
	_, ts, err := p.api.PostMessageContext(ctx, channelID, opts...)
	if err != nil {
		return "", fmt.Errorf("cannot post card of %s to slack: %w", c.IssueKey, err)
	}
	return ts, nil
}

// UpdateCard redraws a posted card, for example with its final State and no Cancel button.
func (p *Poster) UpdateCard(ctx context.Context, channelID, ts string, c Card) error {
	if _, _, _, err := p.api.UpdateMessageContext(ctx, channelID, ts,
		slack.MsgOptionText(Escape(cardText(c)), false),
		slack.MsgOptionBlocks(cardBlocks(c)...),
	); err != nil {
		return fmt.Errorf("cannot update card of %s in slack: %w", c.IssueKey, err)
	}
	return nil
}

// Channel is one Slack channel the bot can see.
type Channel struct {
	ID, Name string
	IsMember bool
}

// Channels lists the public channels and the private channels the bot can see, archived ones left out.
func (p *Poster) Channels(ctx context.Context) ([]Channel, error) {
	var out []Channel
	cursor := ""
	for {
		chans, next, err := p.api.GetConversationsContext(ctx, &slack.GetConversationsParameters{
			Types:           []string{"public_channel", "private_channel"},
			ExcludeArchived: true,
			Limit:           channelPageSize,
			Cursor:          cursor,
		})
		if err != nil {
			return nil, fmt.Errorf("cannot list slack channels: %w", err)
		}
		for _, c := range chans {
			out = append(out, Channel{ID: c.ID, Name: c.Name, IsMember: c.IsMember})
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
}

func cardText(c Card) string {
	text := fmt.Sprintf("%s %s", c.IssueKey, c.Title)
	if c.State != "" {
		text = fmt.Sprintf("%s (%s)", text, c.State)
	}
	return text
}

func cardBlocks(c Card) []slack.Block {
	// the key is text, not a link, unless the url is http(s): Slack would run any other scheme
	head := Escape(c.IssueKey)
	if strings.HasPrefix(c.URL, "http://") || strings.HasPrefix(c.URL, "https://") {
		head = fmt.Sprintf("<%s|%s>", urlEscaper.Replace(c.URL), head)
	}
	text := fmt.Sprintf("*%s* %s", head, Escape(c.Title))
	if c.State != "" {
		text = fmt.Sprintf("%s\n_%s_", text, Escape(c.State))
	}
	section := slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil)
	blocks := []slack.Block{section}
	if c.State == "" {
		blocks = append(blocks, slack.NewActionBlock("card-actions",
			slack.NewButtonBlockElement(CancelAction, c.IssueKey,
				slack.NewTextBlockObject(slack.PlainTextType, cancelButtonText, false, false)).WithConfirm(cancelConfirm(c.IssueKey))))
	}
	return blocks
}

// cancelConfirm makes Slack ask before a Cancel click counts: one wrong tap must not end a task.
func cancelConfirm(issueKey string) *slack.ConfirmationBlockObject {
	plain := func(text string) *slack.TextBlockObject {
		return slack.NewTextBlockObject(slack.PlainTextType, text, false, false)
	}
	confirm := slack.NewConfirmationBlockObject(plain("Cancel the task?"),
		plain(fmt.Sprintf("%s stops and its Linear issue is canceled.", issueKey)), plain("Cancel the task"), plain("Keep it"))
	return confirm.WithStyle(slack.StyleDanger)
}

// BugCard is the message that shows one bug of a test thread, with the Fix and Cancel buttons of its bug issue.
type BugCard struct {
	IssueKey string
	URL      string
	Number   int
	Summary  string
	Why      string
	ThreadTS string
	State string
}

// BugCard posts the card of a bug in its test thread and returns its ts.
func (p *Poster) BugCard(ctx context.Context, channelID string, c BugCard) (string, error) {
	_, ts, err := p.api.PostMessageContext(ctx, channelID,
		slack.MsgOptionText(Escape(c.Text()), false),
		slack.MsgOptionBlocks(bugCardBlocks(c)...),
		slack.MsgOptionTS(c.ThreadTS),
		slack.MsgOptionDisableLinkUnfurl(),
		slack.MsgOptionDisableMediaUnfurl(),
	)
	if err != nil {
		return "", fmt.Errorf("cannot post bug %d of %s to slack: %w", c.Number, c.IssueKey, err)
	}
	return ts, nil
}

// CloseBugCard redraws a clicked bug card from its plain text, with state in place of the buttons.
func (p *Poster) CloseBugCard(ctx context.Context, channelID, ts, text, state string) error {
	text = Escape(unescaper.Replace(text))
	if _, _, _, err := p.api.UpdateMessageContext(ctx, channelID, ts,
		slack.MsgOptionText(text, false),
		slack.MsgOptionBlocks(
			slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil),
			slack.NewContextBlock("bug-state", slack.NewTextBlockObject(slack.PlainTextType, state, false, false)),
		),
	); err != nil {
		return fmt.Errorf("cannot close bug card %s in slack: %w", ts, err)
	}
	return nil
}

// Text is the plain text of the card, the one CloseBugCard redraws it from.
func (c BugCard) Text() string {
	return fmt.Sprintf("Bug %d added to %s: %s. Why it is a bug: %s.", c.Number, c.IssueKey, c.Summary, c.Why)
}

func bugCardBlocks(c BugCard) []slack.Block {
	head := Escape(c.IssueKey)
	if strings.HasPrefix(c.URL, "http://") || strings.HasPrefix(c.URL, "https://") {
		head = fmt.Sprintf("<%s|%s>", urlEscaper.Replace(c.URL), head)
	}
	text := fmt.Sprintf("🐞 *Bug %d* added to *%s*: %s\n_Why it is a bug:_ %s.", c.Number, head, Escape(c.Summary), Escape(c.Why))
	section := slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil)
	if c.State != "" {
		return []slack.Block{section, slack.NewContextBlock("card-closed", slack.NewTextBlockObject(slack.PlainTextType, c.State, false, false))}
	}
	value := fmt.Sprintf("%s %s", c.ThreadTS, c.IssueKey)
	return []slack.Block{section, slack.NewActionBlock("bug-actions",
		slack.NewButtonBlockElement(FixBugsAction, value,
			slack.NewTextBlockObject(slack.PlainTextType, fixButtonText, false, false)).WithStyle(slack.StylePrimary),
		slack.NewButtonBlockElement(CancelBugsAction, value,
			slack.NewTextBlockObject(slack.PlainTextType, cancelButtonText, false, false)).WithStyle(slack.StyleDanger).WithConfirm(cancelConfirm(c.IssueKey)),
	)}
}

// NotPosted reports whether slack answered a post with a clear rejection, so the message is surely not in the channel.
// A transport error or a timeout is not one: slack may have posted the message before the answer got lost.
func NotPosted(err error) bool {
	var apiErr slack.SlackErrorResponse
	var rateErr *slack.RateLimitedError
	return errors.As(err, &apiErr) || errors.As(err, &rateErr)
}

// ErrorCode returns the code of a call that slack rejected, such as not_in_channel; it is empty for any other error.
func ErrorCode(err error) string {
	var apiErr slack.SlackErrorResponse
	if errors.As(err, &apiErr) {
		return apiErr.Err
	}
	return ""
}

// Board is the status of one project channel: the test that runs on the device, the open PRs and the work in progress.
type Board struct {
	Channel string
	// Test is the running test of the channel; its Repo is empty when none runs.
	Test BoardTest
	PRs  []BoardPR
	Work []BoardWork
}

// BoardTest is a running test: the PR test of a run when IssueKey is set, else the default branch test of the test
// command in ThreadTS.
type BoardTest struct {
	IssueKey string
	ThreadTS string
	Repo     string
	Label    string
	Detail   string
	AppURL   string
}

// BoardPR is one open PR of a run, with a Merge button. State, when set, replaces the button.
type BoardPR struct {
	IssueKey  string
	Title     string
	PRURL     string
	Repo      string
	ThreadURL string
	// Left is about how long the task still takes.
	Left  string
	State string
}

// BoardWork is one run that has no open PR.
type BoardWork struct {
	IssueKey  string
	Title     string
	ThreadURL string
	Detail    string
}

// BoardRow is the clicked row of a posted board: the board message and the block id of the row.
type BoardRow struct {
	ChannelID string
	TS        string
	// ThreadTS is the thread of the board, where a line about the click goes.
	ThreadTS string
	Text     string
	Blocks   []slack.Block
	BlockID  string
}

// Board posts the status board in a thread.
func (p *Poster) Board(ctx context.Context, channelID, threadTS string, b Board) error {
	if _, _, err := p.api.PostMessageContext(ctx, channelID,
		slack.MsgOptionText(Escape(boardText(b)), false),
		slack.MsgOptionBlocks(boardBlocks(b)...),
		slack.MsgOptionDisableLinkUnfurl(),
		slack.MsgOptionDisableMediaUnfurl(),
		slack.MsgOptionTS(threadTS),
	); err != nil {
		return fmt.Errorf("cannot post the status board of #%s: %w", b.Channel, err)
	}
	return nil
}

// CloseBoardRow redraws a posted board with state in place of the button of one row; every other row stays as it is.
func (p *Poster) CloseBoardRow(ctx context.Context, r BoardRow, state string) error {
	blocks := make([]slack.Block, 0, len(r.Blocks))
	for _, b := range r.Blocks {
		section, ok := b.(*slack.SectionBlock)
		if !ok || section.BlockID != r.BlockID || section.Text == nil {
			blocks = append(blocks, b)
			continue
		}
		text := fmt.Sprintf("%s\n_%s_", section.Text.Text, Escape(state))
		blocks = append(blocks, slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil,
			slack.SectionBlockOptionBlockID(r.BlockID)))
	}
	if _, _, _, err := p.api.UpdateMessageContext(ctx, r.ChannelID, r.TS,
		slack.MsgOptionText(Escape(unescaper.Replace(r.Text)), false),
		slack.MsgOptionBlocks(blocks...),
	); err != nil {
		return fmt.Errorf("cannot close row %s of the status board %s: %w", r.BlockID, r.TS, err)
	}
	return nil
}

func boardText(b Board) string {
	test := "no test runs"
	if b.Test.Repo != "" {
		test = "a test runs"
	}
	return fmt.Sprintf("Autopilot status of #%s: %s, %d PRs to merge, %d in progress.", b.Channel, test, len(b.PRs), len(b.Work))
}

func boardBlocks(b Board) []slack.Block {
	blocks := []slack.Block{boardSection("", fmt.Sprintf("📋 *Autopilot status of #%s*", Escape(b.Channel)), nil)}
	if b.Test.Repo == "" && len(b.PRs) == 0 && len(b.Work) == 0 {
		return append(blocks, boardSection("", "Nothing runs: no test, no PR to merge, no work in progress.", nil))
	}
	if b.Test.Repo != "" {
		parts := []string{fmt.Sprintf("🧪 *Test running:* %s", Escape(b.Test.Label)), Escape(b.Test.Detail)}
		if isWebURL(b.Test.AppURL) {
			parts = append(parts, webLink(b.Test.AppURL, openAppText))
		}
		action, value := BoardStopTestAction, fmt.Sprintf("%s %s", b.Test.IssueKey, b.Test.Repo)
		if b.Test.IssueKey == "" {
			action, value = BoardStopMainTestAction, fmt.Sprintf("%s %s", b.Test.ThreadTS, b.Test.Repo)
		}
		stop := slack.NewButtonBlockElement(action, value, slack.NewTextBlockObject(slack.PlainTextType, stopTestText, false, false)).
			WithStyle(slack.StyleDanger)
		blocks = append(blocks, boardSection("board-test", strings.Join(parts, " · "), stop))
	}
	if len(b.PRs) > 0 {
		blocks = append(blocks, boardSection("", "✅ *Ready to merge*", nil))
	}
	for i, pr := range b.PRs {
		parts := []string{fmt.Sprintf("*%s*", webLink(pr.PRURL, pr.IssueKey))}
		parts = appendSet(parts, Escape(pr.Title), Escape(pr.Repo), Escape(pr.Left))
		if isWebURL(pr.ThreadURL) {
			parts = append(parts, webLink(pr.ThreadURL, "thread"))
		}
		text := strings.Join(parts, " · ")
		if pr.State != "" {
			blocks = append(blocks, boardSection("", fmt.Sprintf("%s\n_%s_", text, Escape(pr.State)), nil))
			continue
		}
		merge := slack.NewButtonBlockElement(BoardMergeAction, fmt.Sprintf("%s %s", pr.IssueKey, pr.PRURL),
			slack.NewTextBlockObject(slack.PlainTextType, mergeButtonText, false, false)).WithStyle(slack.StylePrimary)
		blocks = append(blocks, boardSection(fmt.Sprintf("board-pr-%d", i), text, merge))
	}
	if len(b.Work) > 0 {
		blocks = append(blocks, boardSection("", "⏳ *In progress*", nil))
	}
	for _, w := range b.Work {
		parts := appendSet([]string{fmt.Sprintf("*%s*", webLink(w.ThreadURL, w.IssueKey))}, Escape(w.Title), Escape(w.Detail))
		blocks = append(blocks, boardSection("", strings.Join(parts, " · "), nil))
	}
	if len(blocks) > maxBlocks {
		hidden := len(blocks) - maxBlocks + 1
		blocks = append(blocks[:maxBlocks-1], slack.NewContextBlock("board-more",
			slack.NewTextBlockObject(slack.PlainTextType, fmt.Sprintf("%d more rows do not fit in one message.", hidden), false, false)))
	}
	return blocks
}

// boardSection is a mrkdwn section; a button, when set, sits at its right.
func boardSection(blockID, text string, button *slack.ButtonBlockElement) *slack.SectionBlock {
	var accessory *slack.Accessory
	if button != nil {
		accessory = slack.NewAccessory(button)
	}
	return slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, accessory,
		slack.SectionBlockOptionBlockID(blockID))
}

// appendSet appends the parts that are not empty.
func appendSet(parts []string, more ...string) []string {
	for _, p := range more {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

func isWebURL(u string) bool {
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

// webLink is a link with the label, or the label alone when the url is not http(s): Slack would run any other scheme.
func webLink(u, label string) string {
	if !isWebURL(u) {
		return Escape(label)
	}
	return fmt.Sprintf("<%s|%s>", urlEscaper.Replace(u), Escape(label))
}
