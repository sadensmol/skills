package controllerslack

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/slack-go/slack/slackevents"

	"github.com/sadensmol/autopilot/internal/slackpost"
)

const workTimeout = 10 * time.Minute

// contentSubtypes are the message subtypes that carry what the author wrote: a plain message, one
// with files attached, a /me message and a thread reply also sent to the channel.
var contentSubtypes = []string{"", "file_share", "me_message", "thread_broadcast"}

// Message is one owner message in a served channel.
type Message struct {
	ChannelID string
	UserID    string
	Text      string
	TS        string
	// ThreadTS is empty for a top-level message.
	ThreadTS string
	Files    []File
	// Voice is true when Text holds the transcript of an audio file of the message.
	Voice bool
	// Quote is the text of the message that a Telegram message replies to; Slack messages have none.
	Quote string
	// QuoteAuthor names who wrote Quote, in words for the control room.
	QuoteAuthor string
}

// File is a file attached to a message; URL needs the bot token and the files:read scope.
type File struct {
	Name     string
	Mimetype string
	URL      string
}

// IIntake takes the owner's messages: a top-level one is a new request, a thread reply may answer an ask.
type IIntake interface {
	NewRequest(ctx context.Context, m Message) error
	ThreadReply(ctx context.Context, m Message) error
	FixBugs(ctx context.Context, c BugClick) error
	CancelBugs(ctx context.Context, c BugClick) error
	ReplaceMainTest(ctx context.Context, c ReplaceMainTestClick) error
	// StartMainTest takes a click on the Test button of a live line: the default branch test of the thread's repo.
	StartMainTest(ctx context.Context, c ReplaceMainTestClick) error
}

// BugClick is a click on the Fix or Cancel button of a bug card in a test thread.
type BugClick struct {
	ThreadTS  string
	IssueKey  string
	ChannelID string
	MessageTS string
	// CardText is the plain text of the clicked card, so the card can be redrawn without its buttons.
	CardText string
}

// CancelClick is a click on a card's Cancel button.
type CancelClick struct {
	IssueKey  string
	ChannelID string
	MessageTS string
}

type ICanceller interface {
	Cancel(ctx context.Context, c CancelClick) error
}

// MergeClick is a click on the Merge button of a PR card. MessageTS is the clicked card; it is empty for a click on
// a status board, and the stored card of the PR is redrawn then.
type MergeClick struct {
	IssueKey  string
	PRURL     string
	ChannelID string
	MessageTS string
}

type IMerger interface {
	Merge(ctx context.Context, c MergeClick) error
}

// TestClick is a click on the Test button of a PR card.
type TestClick struct {
	IssueKey  string
	PRURL     string
	ChannelID string
}

// StopTestClick is a click on the Stop test button of a started test.
type StopTestClick struct {
	IssueKey  string
	Repo      string
	ChannelID string
}

// StopMainTestClick is a click on the Stop test button of a default branch test that a test command started.
// MessageTS and CardText are the clicked card, which the click redraws without its buttons.
type StopMainTestClick struct {
	ThreadTS  string
	Repo      string
	ChannelID string
	MessageTS string
	CardText  string
}

// ReplaceMainTestClick is a click on the button of a test command that found the device busy: it stops the test
// that holds the device and starts the default branch test of the thread.
type ReplaceMainTestClick struct {
	ThreadTS  string
	Repo      string
	ChannelID string
}

type ITester interface {
	Test(ctx context.Context, c TestClick) error
	// ReplaceClick stops the test that holds the device and starts the PR test of the click.
	ReplaceClick(ctx context.Context, c TestClick) error
	StopClick(ctx context.Context, c StopTestClick) error
	StopMainClick(ctx context.Context, c StopMainTestClick) error
}

// BoardMergeClick is a click on the Merge button of a row of a status board.
type BoardMergeClick struct {
	IssueKey string
	PRURL    string
	Row      slackpost.BoardRow
}

// BoardStopTestClick is a click on the Stop test button of a status board: the PR test of a run when IssueKey is
// set, else the default branch test of the test command in ThreadTS.
type BoardStopTestClick struct {
	IssueKey string
	ThreadTS string
	Repo     string
	Row      slackpost.BoardRow
}

// IBoard takes the clicks on a status board.
type IBoard interface {
	MergeClick(ctx context.Context, c BoardMergeClick) error
	StopTestClick(ctx context.Context, c BoardStopTestClick) error
}

// ReviewClick is a click on the Approve or Request changes button of a local review message. Approve is false for
// Request changes.
type ReviewClick struct {
	IssueKey  string
	ReviewID  string
	UserID    string
	ChannelID string
	MessageTS string
	Approve   bool
}

// IReviewer takes the decisions on local document reviews.
type IReviewer interface {
	Decide(ctx context.Context, c ReviewClick) error
}

// IConnection hears when the connection to Slack comes and goes: no event arrives in between. It hears each message
// that arrives, and Deaf tells when a connection that looks live misses messages.
type IConnection interface {
	Connected()
	Lost()
	Heard(channelID, ts string)
	Deaf() <-chan struct{}
}

type HandlerData struct {
	// Connection may be nil.
	Connection IConnection
	OwnerID    string
	ChannelIDs []string
	Intake     IIntake
	Canceller  ICanceller
	Merger     IMerger
	Tester     ITester
	Board      IBoard
	Reviewer   IReviewer
}

// Handler gates events to the owner and the served channels, then runs the work after the ack.
type Handler struct {
	ownerID    string
	channelIDs []string
	intake     IIntake
	canceller  ICanceller
	merger     IMerger
	tester     ITester
	board      IBoard
	reviewer   IReviewer
	connection IConnection
	background context.Context
	pending    sync.WaitGroup
}

// NewHandler takes background as the parent of the work that outlives an ack.
func NewHandler(background context.Context, d HandlerData) *Handler {
	return &Handler{
		ownerID:    d.OwnerID,
		channelIDs: slices.Clone(d.ChannelIDs),
		intake:     d.Intake,
		canceller:  d.Canceller,
		merger:     d.Merger,
		tester:     d.Tester,
		board:      d.Board,
		reviewer:   d.Reviewer,
		connection: d.Connection,
		background: background,
	}
}

// Wait blocks until all work started by events has finished.
func (h *Handler) Wait() {
	h.pending.Wait()
}

func (h *Handler) connected() {
	if h.connection != nil {
		h.connection.Connected()
	}
}

func (h *Handler) lost() {
	if h.connection != nil {
		h.connection.Lost()
	}
}

// deaf is nil without a connection, so it never fires.
func (h *Handler) deaf() <-chan struct{} {
	if h.connection == nil {
		return nil
	}
	return h.connection.Deaf()
}

func (h *Handler) served(channelID string) bool {
	return slices.Contains(h.channelIDs, channelID)
}

// Message takes a message event; a plain message of any person in a served channel counts: only people with
// access to the channel can write there.
func (h *Handler) Message(ctx context.Context, e *slackevents.MessageEvent) {
	log.Ctx(ctx).Debug().Msgf("slack message %s in %s from %s, subtype %q, served %t", e.TimeStamp, e.Channel, e.User, e.SubType, h.served(e.Channel))
	if h.connection != nil {
		h.connection.Heard(e.Channel, e.TimeStamp)
	}
	// other subtypes mark an edit, a delete, a join or a channel change; none of them is a request
	if !slices.Contains(contentSubtypes, e.SubType) || e.BotID != "" || e.User == "" || !h.served(e.Channel) {
		return
	}
	m := Message{ChannelID: e.Channel, UserID: e.User, Text: e.Text, TS: e.TimeStamp, Files: filesOf(e)}
	if e.ThreadTimeStamp != "" && e.ThreadTimeStamp != e.TimeStamp {
		m.ThreadTS = e.ThreadTimeStamp
	}
	h.pending.Go(func() {
		workCtx, cancel := context.WithTimeout(h.background, workTimeout)
		defer cancel()
		var err error
		if m.ThreadTS == "" {
			err = h.intake.NewRequest(workCtx, m)
		} else {
			err = h.intake.ThreadReply(workCtx, m)
		}
		if err != nil {
			log.Ctx(workCtx).Error().Err(err).Msgf("cannot handle message %s in %s", m.TS, m.ChannelID)
		}
	})
}

func filesOf(e *slackevents.MessageEvent) []File {
	if e.Message == nil {
		return nil
	}
	files := make([]File, 0, len(e.Message.Files))
	for _, f := range e.Message.Files {
		files = append(files, File{Name: f.Name, Mimetype: f.Mimetype, URL: f.URLPrivateDownload})
	}
	return files
}
