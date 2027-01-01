package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/plannotator"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
)

type IDocumentReviewGit interface {
	View(ctx context.Context, prURL string) (gh.PullRequest, error)
	Files(ctx context.Context, prURL string) ([]string, error)
	SetDocumentReviewStatus(ctx context.Context, prURL, sha, state string) error
}

// IDocumentReviewSlack posts review links, removes their buttons and reads a person's reply in a run thread.
type IDocumentReviewSlack interface {
	Thread(ctx context.Context, channelID, threadTS, text string) error
	ReviewCard(ctx context.Context, channelID, threadTS string, c slackpost.ReviewCard) (string, error)
	CloseCard(ctx context.Context, location slackpost.CardLocation, state string) error
	Reply(ctx context.Context, channelID, threadTS, ts string) (slackpost.Message, error)
}

// IDocumentReviewRuns is the part of the run store that document reviews use.
type IDocumentReviewRuns interface {
	ITestRuns
	MarkOwnerRound(ctx context.Context, key domain.IssueKey, now time.Time) error
}

type DocumentReviewsData struct {
	Dir string
	Workspace string
	Registry config.Registry
	Runs IDocumentReviewRuns
	Slots ITestSlots
	GH IDocumentReviewGit
	Slack IDocumentReviewSlack
	Waker IRunWaker
	Bin string
	Background context.Context
	OpenTunnel func(context.Context, string) (string, error)
	// OpenLink, when set, opens local review links in place of OpenTunnel, so a link that stops working is seen.
	OpenLink func(context.Context, string) (ReviewLink, error)
	// Events is the service's own record of opened reviews and verified owner approvals.
	Events *repository.DocumentReviewEvent
}

// ReviewLink is a public review link; Closed is closed when the link stops working.
type ReviewLink struct {
	URL string
	Closed <-chan struct{}
}

// reviewEnd is why the service ends a live review page; the empty value means the page ended by itself.
type reviewEnd string

const (
	endStop reviewEnd = "stop"
	endShutdown reviewEnd = "shutdown"
	endDecided reviewEnd = "decided"
	endRunEnded reviewEnd = "run ended"
)

// relaunchPause is how long the service waits before it opens a local review again after a failed reopen.
const relaunchPause = 30 * time.Second

type liveDocumentReview struct {
	record domain.DocumentReview
	session *plannotator.Session
	// ended gets the exit of the session.
	ended chan error
	// cancel ends the link and the page; stopSession ends only the page.
	cancel context.CancelFunc
	stopSession context.CancelFunc
	reviewCtx context.Context
	link ReviewLink
	start plannotator.StartData
	done chan struct{}
	end reviewEnd
}

// reviewInterrupted is the decision of a review that ended with the service before the owner decided.
const reviewInterrupted = "interrupted"

// reviewFailed is the decision of a review that failed in the service or after the owner's approval.
const reviewFailed = "failed"

// the feedback of a review that failed before the owner could open it
const (
	reviewTunnelFailed = "could not open the local review tunnel"
	reviewStartFailed = "Plannotator did not start; see the review process log"
	reviewImagesFailed = "review images did not pass endpoint verification"
)

// relaunchable reports whether an unchanged review must start again: the service ended or failed it before the owner decided.
func (r *DocumentReviews) relaunchable(current domain.DocumentReview) bool {
	if r.live[current.ID] != nil || current.ChatApproval != "" { return false }
	failedStart := current.Decision == reviewFailed && slices.Contains([]string{reviewTunnelFailed, reviewStartFailed, reviewImagesFailed}, current.Feedback)
	return current.Decision == reviewInterrupted || failedStart
}

type DocumentReviews struct {
	d DocumentReviewsData
	store *repository.DocumentReview
	mu sync.Mutex
	live map[string]*liveDocumentReview
	// retryAt holds, by review id, when a local review whose reopen failed may be opened again.
	retryAt map[string]time.Time
}

func NewDocumentReviews(d DocumentReviewsData) *DocumentReviews {
	return &DocumentReviews{d: d, store: repository.NewDocumentReview(d.Dir), live: map[string]*liveDocumentReview{}, retryAt: map[string]time.Time{}}
}

func (r *DocumentReviews) Enabled(run domain.Run, name string) bool {
	project, ok := r.d.Registry.Project(run.Product)
	if !ok { return false }
	repo, ok := project.Repo(name)
	return ok && (repo.Review.Enabled() || repo.Review.Mode == "local")
}

func (r *DocumentReviews) Start(ctx context.Context, key domain.IssueKey, name string) (domain.DocumentReview, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, repo, prURL, err := r.target(ctx, key, name)
	if err != nil {
		return domain.DocumentReview{}, err
	}
	if !repo.Review.Enabled() {
		return domain.DocumentReview{}, errors.New("this repo has no document review policy")
	}
	if repo.Review.Mode == "local" { return domain.DocumentReview{}, errors.New("this repo requires local-review before push or PR registration") }
	slot, held, err := r.d.Slots.Current()
	if err != nil {
		return domain.DocumentReview{}, fmt.Errorf("cannot read the review's preview slot: %w", err)
	}
	if !held || !slot.Of(r.d.Workspace, key, name) || slot.SHA == "" {
		return domain.DocumentReview{}, errors.New("start the registered PR preview and wait for readiness before document review")
	}
	probe, err := http.NewRequestWithContext(ctx, http.MethodGet, repo.Test.Probe(), nil)
	if err != nil {
		return domain.DocumentReview{}, fmt.Errorf("cannot probe the PR preview: %w", err)
	}
	answer, err := (&http.Client{Timeout: 3 * time.Second}).Do(probe)
	if err != nil {
		return domain.DocumentReview{}, fmt.Errorf("the PR preview is not running: %w", err)
	}
	answer.Body.Close()
	if answer.StatusCode < 200 || answer.StatusCode >= 300 {
		return domain.DocumentReview{}, fmt.Errorf("the PR preview is not ready (HTTP %d)", answer.StatusCode)
	}
	pr, err := r.d.GH.View(ctx, prURL)
	if err != nil {
		return domain.DocumentReview{}, fmt.Errorf("cannot read the reviewed PR: %w", err)
	}
	if pr.State != "OPEN" || pr.HeadRefOID == "" || slot.SHA != pr.HeadRefOID {
		return domain.DocumentReview{}, errors.New("the running preview is not the current open PR head; stop and restart its test")
	}
	files, err := r.requiredFiles(ctx, repo, prURL)
	if err != nil {
		return domain.DocumentReview{}, err
	}
	if len(files) == 0 {
		return domain.DocumentReview{}, errors.New("this PR changes no document covered by its review policy")
	}
	type sourceDocument struct { path string; body []byte; digest string }
	var sources []sourceDocument
	for _, file := range files {
		body, err := exec.CommandContext(ctx, "git", "-C", slot.Dir, "show", fmt.Sprintf("%s:%s", slot.SHA, file)).Output()
		if err != nil {
			return domain.DocumentReview{}, fmt.Errorf("cannot snapshot %s at the reviewed head: %w", file, err)
		}
		if len(body) > 2<<20 {
			return domain.DocumentReview{}, fmt.Errorf("review document %s exceeds 2 MiB", file)
		}
		sources = append(sources, sourceDocument{path: file, body: body, digest: fmt.Sprintf("%x", sha256.Sum256(body))})
	}
	current, err := r.store.Current(key, name)
	if err != nil && !errors.Is(err, domain.ErrNotFound) { return domain.DocumentReview{}, err }
	unchanged := err == nil && current.PRURL == prURL && len(current.Documents) == len(sources)
	for _, source := range sources {
		unchanged = unchanged && slices.ContainsFunc(current.Documents, func(doc domain.ReviewedDocument) bool {
			return doc.Path == source.path && doc.SHA256 == source.digest
		})
	}
	if unchanged && !r.relaunchable(current) && r.known(ctx, current) {
		if current.SHA != slot.SHA {
			if err := r.recordEquivalentHead(ctx, current, slot.SHA); err != nil { return domain.DocumentReview{}, err }
		}
		if current.SHA != slot.SHA && !slices.Contains(current.EquivalentHeads, slot.SHA) {
			current.EquivalentHeads = append(current.EquivalentHeads, slot.SHA)
			current.StatusReported = false
			if err := r.store.Save(current, false); err != nil { return domain.DocumentReview{}, err }
			if live := r.live[current.ID]; live != nil { live.record = current }
		}
		return current, nil
	}
	if len(r.live) > 0 {
		return domain.DocumentReview{}, errors.New("a document review still runs; close its test before reviewing changed documents")
	}
	id := uuid.NewString()
	record := domain.DocumentReview{ID: id, IssueKey: key, Repo: name, PRURL: prURL, SHA: slot.SHA, Dir: filepath.Join(r.d.Dir, id), Decision: "starting"}
	var documents []string
	for _, source := range sources {
		snapshot := filepath.Join(record.Dir, "documents", filepath.FromSlash(source.path))
		if err := os.MkdirAll(filepath.Dir(snapshot), 0o700); err != nil {
			return domain.DocumentReview{}, fmt.Errorf("cannot create review snapshot folder: %w", err)
		}
		if err := os.WriteFile(snapshot, source.body, 0o400); err != nil {
			return domain.DocumentReview{}, fmt.Errorf("cannot create review snapshot: %w", err)
		}
		record.Documents = append(record.Documents, domain.ReviewedDocument{Path: source.path, SHA256: source.digest, Snapshot: snapshot})
		documents = append(documents, snapshot)
	}
	return r.launch(ctx, documentReviewLaunch{run: run, repo: repo, record: record, documents: documents})
}

type documentReviewLaunch struct {
	run domain.Run
	repo config.Repo
	record domain.DocumentReview
	documents []string
	// relaunch opens a review again whose link stopped working: its messages are replaced by a new one.
	relaunch bool
}

func (r *DocumentReviews) launch(ctx context.Context, d documentReviewLaunch) (domain.DocumentReview, error) {
	run, repo, record, documents := d.run, d.repo, d.record, d.documents
	if err := r.store.Save(record, !d.relaunch); err != nil {
		return domain.DocumentReview{}, err
	}
	if !record.Local {
		if err := r.d.GH.SetDocumentReviewStatus(ctx, record.PRURL, record.SHA, "pending"); err != nil { return domain.DocumentReview{}, err }
	}
	reviewCtx, cancel := context.WithCancel(r.d.Background)
	link, err := r.openLink(reviewCtx, record.Local, repo.Review.Port)
	if err != nil {
		cancel()
		if d.relaunch { return domain.DocumentReview{}, fmt.Errorf("cannot open the review link again: %w", err) }
		record.Decision, record.Feedback = reviewFailed, reviewTunnelFailed
		if saveErr := r.store.Save(record, false); saveErr != nil { log.Error().Err(saveErr).Msg("cannot preserve the failed document review") }
		return domain.DocumentReview{}, fmt.Errorf("cannot open the review tunnel: %w", err)
	}
	start := plannotator.StartData{
		Bin: r.d.Bin, Dir: record.Dir, Documents: documents, Port: repo.Review.Port, URL: link.URL,
		Title: fmt.Sprintf("%s / %s / %s", record.IssueKey, record.Repo, record.SHA),
	}
	live := &liveDocumentReview{record: record, cancel: cancel, reviewCtx: reviewCtx, link: link, start: start, done: make(chan struct{})}
	if err := r.startSession(live); err != nil {
		cancel()
		if d.relaunch { return domain.DocumentReview{}, err }
		record.Decision, record.Feedback = reviewFailed, reviewStartFailed
		if saveErr := r.store.Save(record, false); saveErr != nil { log.Error().Err(saveErr).Msg("cannot preserve the failed document review") }
		return domain.DocumentReview{}, err
	}
	var images []string
	for _, asset := range record.Assets { images = append(images, asset.Snapshot) }
	if err := live.session.VerifyAssets(ctx, images); err != nil {
		cancel()
		<-live.ended
		if d.relaunch { return domain.DocumentReview{}, err }
		record.Decision, record.Feedback = reviewFailed, reviewImagesFailed
		if saveErr := r.store.Save(record, false); saveErr != nil { log.Error().Err(saveErr).Msg("cannot preserve image verification failure") }
		return domain.DocumentReview{}, err
	}
	record.Decision, record.URL = "open", link.URL
	if err := r.store.Save(record, false); err != nil {
		cancel()
		<-live.ended
		return domain.DocumentReview{}, err
	}
	if !d.relaunch {
		if err := r.recordOpened(ctx, record); err != nil {
			cancel()
			<-live.ended
			record.Decision, record.Feedback = "failed", "the service could not record that it opened this review"
			if saveErr := r.store.Save(record, false); saveErr != nil { log.Error().Err(saveErr).Msg("cannot preserve the unrecorded document review") }
			return domain.DocumentReview{}, fmt.Errorf("cannot record the opened review: %w", err)
		}
	}
	live.record = record
	r.live[record.ID] = live
	go r.supervise(live)
	if !record.Local {
		if err := r.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, fmt.Sprintf("Review the draft at %s\nReviewed commit: %s\nApprove only when this version is ready. Comments return to this run.", link.URL, record.SHA)); err != nil {
			return record, fmt.Errorf("review started, but its Slack link could not be posted: %w", err)
		}
		return record, nil
	}
	return r.postLink(ctx, run, record)
}

// postLink posts the review link with its buttons; the messages of an earlier link of the review lose theirs.
func (r *DocumentReviews) postLink(ctx context.Context, run domain.Run, record domain.DocumentReview) (domain.DocumentReview, error) {
	ts, err := r.d.Slack.ReviewCard(ctx, run.ChannelID, run.ThreadTS, slackpost.ReviewCard{
		IssueKey: string(record.IssueKey), ReviewID: record.ID,
		Text: fmt.Sprintf("Review the draft at %s\nReviewed commit: %s\nApprove or Request changes with the buttons below; a text reply never approves.", record.URL, record.SHA),
	})
	if err != nil {
		return record, fmt.Errorf("review started, but its Slack link could not be posted: %w", err)
	}
	replaced := record.Messages
	record.Messages = []string{ts}
	for _, old := range replaced {
		if err := r.d.Slack.CloseCard(ctx, slackpost.CardLocation{ChannelID: run.ChannelID, ThreadTS: run.ThreadTS, TS: old}, linkReplacedState); err != nil {
			if errors.Is(err, ErrCardCloseHeld) {
				log.Debug().Ctx(ctx).Err(err).Msgf("the buttons of the replaced review link %s of %s wait for their close retry", old, record.IssueKey)
			} else {
				log.Warn().Err(err).Msgf("cannot remove the buttons of the replaced review link %s of %s", old, record.IssueKey)
			}
			record.Messages = append(record.Messages, old)
		}
	}
	if err := r.keep(record); err != nil {
		return record, err
	}
	return record, nil
}

func (r *DocumentReviews) openLink(ctx context.Context, local bool, port int) (ReviewLink, error) {
	origin := fmt.Sprintf("http://127.0.0.1:%d", port)
	if local && r.d.OpenLink != nil {
		return r.d.OpenLink(ctx, origin)
	}
	url, err := r.d.OpenTunnel(ctx, origin)
	return ReviewLink{URL: url}, err
}

// startSession starts the review page of live on its link; the caller holds the lock.
func (r *DocumentReviews) startSession(live *liveDocumentReview) error {
	if err := os.Remove(filepath.Join(live.record.Dir, "result.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot clear the previous review result: %w", err)
	}
	sessionCtx, stopSession := context.WithCancel(live.reviewCtx)
	session, err := plannotator.Start(sessionCtx, live.start)
	if err != nil {
		stopSession()
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- session.Wait() }()
	live.session, live.stopSession, live.ended = session, stopSession, ended
	return nil
}

// keep saves a review and the copy of its live page; the caller holds the lock.
func (r *DocumentReviews) keep(record domain.DocumentReview) error {
	if err := r.store.Save(record, false); err != nil {
		return err
	}
	if live := r.live[record.ID]; live != nil {
		live.record = record
	}
	return nil
}

func (r *DocumentReviews) target(ctx context.Context, key domain.IssueKey, name string) (domain.Run, config.Repo, string, error) {
	run, err := r.d.Runs.FindByKey(ctx, key)
	if err != nil {
		return domain.Run{}, config.Repo{}, "", fmt.Errorf("cannot find document review run %s: %w", key, err)
	}
	if !run.EndedAt.IsZero() {
		return domain.Run{}, config.Repo{}, "", fmt.Errorf("review run %s has ended", key)
	}
	project, err := runProject(r.d.Registry, run)
	if err != nil {
		return domain.Run{}, config.Repo{}, "", err
	}
	repo, ok := project.Repo(name)
	if !ok {
		return domain.Run{}, config.Repo{}, "", fmt.Errorf("repo %s is not in this run's project", name)
	}
	repos, err := r.d.Runs.Repos(ctx, key)
	if err != nil {
		return domain.Run{}, config.Repo{}, "", fmt.Errorf("cannot read reviewed run repos: %w", err)
	}
	for _, registered := range repos {
		if registered.Repo != name {
			continue
		}
		ref, err := gh.ParsePRURL(registered.PRURL)
		if err != nil || ref.Repo != name || registered.Watch.State == prClosed || registered.Watch.State == prMerged {
			return domain.Run{}, config.Repo{}, "", errors.New("document review requires the run's registered open PR")
		}
		return run, repo, ref.URL(), nil
	}
	return domain.Run{}, config.Repo{}, "", errors.New("document review requires a registered PR")
}

func (r *DocumentReviews) requiredFiles(ctx context.Context, repo config.Repo, prURL string) ([]string, error) {
	files, err := r.d.GH.Files(ctx, prURL)
	if err != nil {
		return nil, fmt.Errorf("cannot find review-required PR documents: %w", err)
	}
	var required []string
	for _, file := range files {
		if path.Clean(file) != file || path.IsAbs(file) || file == ".." || strings.HasPrefix(file, "../") || strings.ContainsAny(file, "\\\n\r") {
			return nil, errors.New("the PR lists an invalid document path")
		}
		if repo.Review.Includes(file) {
			required = append(required, file)
		}
	}
	slices.Sort(required)
	return slices.Compact(required), nil
}

func (r *DocumentReviews) State(key domain.IssueKey, repo string) (domain.DocumentReview, error) {
	return r.store.Current(key, repo)
}

// supervise follows a live review page until it ends for good: a page that ends with no decision of its own opens
// again behind the same link, and a link that stops working is replaced.
func (r *DocumentReviews) supervise(live *liveDocumentReview) {
	defer close(live.done)
	for {
		r.mu.Lock()
		ended, closed := live.ended, live.link.Closed
		r.mu.Unlock()
		select {
		case err := <-ended:
			if !r.sessionEnded(live, err) {
				return
			}
		case <-closed:
			r.mu.Lock()
			live.stopSession()
			r.mu.Unlock()
			<-ended
			if !r.replaceLink(live) {
				return
			}
		}
	}
}

// sessionEnded handles the end of the page of live; it is true when the page runs again.
func (r *DocumentReviews) sessionEnded(live *liveDocumentReview, exit error) bool {
	r.mu.Lock()
	record := live.record
	if live.end == endDecided || live.end == endRunEnded || live.end == endShutdown && record.Local {
		r.forget(live)
		r.mu.Unlock()
		return false
	}
	result, readErr := os.ReadFile(filepath.Join(record.Dir, "result.json"))
	var outcome struct { Decision string `json:"decision"`; Feedback string `json:"feedback"`; ClosedBy string `json:"closedBy"` }
	decided := readErr == nil && json.Unmarshal(result, &outcome) == nil && slices.Contains([]string{"approved", "annotated", "dismissed"}, outcome.Decision) && outcome.ClosedBy != "tab"
	if record.Local && live.end == "" && !decided {
		r.mu.Unlock()
		return r.restartPage(live)
	}
	record.Decision, record.Feedback = "dismissed", noDecisionFeedback
	if decided {
		record.Decision, record.Feedback = outcome.Decision, outcome.Feedback
	}
	if record.Decision == "dismissed" && live.end == endShutdown && readErr != nil {
		record.Decision, record.Feedback = reviewInterrupted, "the service restarted before the owner decided; preserved drafts remain in the review folder"
	}
	if record.Decision == "approved" && exit != nil {
		record.Decision, record.Feedback = reviewFailed, "Plannotator approval did not exit successfully"
	}
	if record.Decision == "approved" {
		for _, doc := range append(append([]domain.ReviewedDocument{}, record.Documents...), record.Assets...) {
			body, err := os.ReadFile(doc.Snapshot)
			expected := doc.SHA256
			if doc.SnapshotSHA256 != "" { expected = doc.SnapshotSHA256 }
			if err != nil || fmt.Sprintf("%x", sha256.Sum256(body)) != expected {
				record.Decision, record.Feedback = "annotated", "the reviewer edited the snapshot; apply the saved edits and request a new review"
			}
		}
	}
	if record.ChatApproval != "" {
		// the owner's approval in the run thread binds the same draft, so closing the page never undoes it
		record.Decision, record.Feedback = live.record.Decision, live.record.Feedback
	}
	pageDecision := record.Local && record.ChatApproval == "" && (record.Decision == "approved" || record.Decision == "annotated")
	if record.Decision == "approved" && record.ChatApproval == "" {
		if err := r.recordApproval(context.WithoutCancel(r.d.Background), record, domain.ApprovedOnPage, fmt.Sprintf("%x", sha256.Sum256(result))); err != nil {
			log.Error().Err(err).Msgf("cannot record the page approval of review %s", record.ID)
			record.Decision, record.Feedback = "failed", "the service could not record the page approval; request a new review"
			pageDecision = false
		}
	}
	if pageDecision {
		record.DecidedIn, record.DecidedAt = "page", time.Now().UTC()
	}
	if err := r.keep(record); err != nil {
		log.Error().Err(err).Msg("cannot preserve the document review outcome")
	}
	r.forget(live)
	r.mu.Unlock()
	if pageDecision {
		ctx, cancel := context.WithTimeout(r.d.Background, time.Minute)
		defer cancel()
		if err := r.closeButtons(ctx, record); err != nil {
			logButtonsKept(ctx, err, record.IssueKey)
		}
	}
	return false
}

// restartPage starts the page of live again behind the same link, with its saved drafts; after three failed starts
// the link is replaced. It is true when the page runs again.
func (r *DocumentReviews) restartPage(live *liveDocumentReview) bool {
	for attempt, pause := range []time.Duration{0, time.Second, 5 * time.Second} {
		select {
		case <-live.reviewCtx.Done():
		case <-time.After(pause):
		}
		r.mu.Lock()
		if live.end != "" || live.reviewCtx.Err() != nil {
			r.settle(live)
			r.mu.Unlock()
			return false
		}
		err := r.startSession(live)
		r.mu.Unlock()
		if err == nil {
			return true
		}
		log.Warn().Err(err).Msgf("cannot open the review page of %s again (attempt %d)", live.record.IssueKey, attempt+1)
	}
	return r.replaceLink(live)
}

// replaceLink opens a new link and page for live, after its link stopped working, and posts the new link once.
// It is true when the review runs on the new link.
func (r *DocumentReviews) replaceLink(live *liveDocumentReview) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	live.cancel()
	if live.end != "" {
		r.settle(live)
		return false
	}
	record := live.record
	ctx, cancel := context.WithTimeout(r.d.Background, 2*time.Minute)
	defer cancel()
	run, err := r.d.Runs.FindByKey(ctx, record.IssueKey)
	if err == nil && run.EndedAt.IsZero() {
		live.reviewCtx, live.cancel = context.WithCancel(r.d.Background)
		live.link, err = r.openLink(live.reviewCtx, record.Local, live.start.Port)
		if err == nil {
			live.start.URL = live.link.URL
			err = r.startSession(live)
		}
		if err == nil {
			record.URL = live.link.URL
			if _, err := r.postLink(ctx, run, record); err != nil {
				log.Warn().Err(err).Msgf("the new review link of %s is open, but its post failed", record.IssueKey)
			}
			return true
		}
	}
	log.Warn().Err(err).Msgf("cannot replace the review link of %s; the service tries again", record.IssueKey)
	r.retryAt[record.ID] = time.Now().Add(relaunchPause)
	r.forget(live)
	return false
}

// noDecisionFeedback is the feedback of a review page that ended with no decision of a person.
const noDecisionFeedback = "review ended without explicit approval; preserved drafts remain in the review folder"

// settle ends live while its page is not running: a stopped review records that it ended with no decision, as a
// stopped page does; the caller holds the lock.
func (r *DocumentReviews) settle(live *liveDocumentReview) {
	if live.end == endStop {
		record := live.record
		record.Decision, record.Feedback = "dismissed", noDecisionFeedback
		if err := r.keep(record); err != nil {
			log.Error().Err(err).Msg("cannot preserve the end of the stopped document review")
		}
	}
	r.forget(live)
}

// forget ends the link of live and drops it from the live reviews; the caller holds the lock.
func (r *DocumentReviews) forget(live *liveDocumentReview) {
	live.cancel()
	if r.live[live.record.ID] == live {
		delete(r.live, live.record.ID)
	}
}

func (r *DocumentReviews) Stop(ctx context.Context, key domain.IssueKey, repo string) error {
	r.mu.Lock()
	var closing []*liveDocumentReview
	for _, live := range r.live {
		if live.record.IssueKey != key || live.record.Repo != repo {
			continue
		}
		if err := live.session.SaveDraft(ctx); err != nil {
			r.mu.Unlock()
			return err
		}
		if live.end == "" {
			live.end = endStop
		}
		live.cancel()
		closing = append(closing, live)
	}
	r.mu.Unlock()
	for _, live := range closing {
		select {
		case <-live.done:
		case <-ctx.Done():
			return fmt.Errorf("cannot close the document review: %w", ctx.Err())
		}
	}
	if err := r.Deliver(ctx); err != nil {
		log.Warn().Err(err).Msg("closed document review keeps its feedback for delivery retry")
	}
	return nil
}

func (r *DocumentReviews) Deliver(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	records, err := r.store.Undelivered()
	if err != nil {
		return err
	}
	var reportErr error
	for _, record := range records {
		if _, live := r.live[record.ID]; live {
			continue
		}
		if record.Decision == "starting" || record.Decision == "open" {
			if record.Local {
				continue
			}
			record.Decision = reviewInterrupted
			body, err := os.ReadFile(filepath.Join(record.Dir, "result.json"))
			var outcome struct { Decision string `json:"decision"`; Feedback string `json:"feedback"` }
			if err == nil && json.Unmarshal(body, &outcome) == nil {
				record.Feedback = outcome.Feedback
				if outcome.Decision == "annotated" || outcome.Decision == "dismissed" { record.Decision = outcome.Decision }
			}
			if err := r.store.Save(record, false); err != nil {
				return err
			}
		}
		runPolicy, err := r.d.Runs.FindByKey(ctx, record.IssueKey)
		if err != nil { return fmt.Errorf("cannot read review delivery policy: %w", err) }
		projectPolicy, err := runProject(r.d.Registry, runPolicy)
		if err != nil { return err }
		repoPolicy, ok := projectPolicy.Repo(record.Repo)
		if !ok { return errors.New("review delivery repo is outside the configured project") }
		localOnly := record.Local || repoPolicy.Review.Mode == "local"
		if localOnly && !record.StatusReported {
			record.StatusReported = true
			if err := r.store.Save(record, false); err != nil { return err }
		}
		if !record.StatusReported {
			current, err := r.store.Current(record.IssueKey, record.Repo)
			if err != nil { return err }
			if current.ID == record.ID {
				state := "failure"
				statusHead := record.SHA
				if record.Decision == "approved" {
					run, err := r.d.Runs.FindByKey(ctx, record.IssueKey)
					if err != nil { return fmt.Errorf("cannot verify the approved review run: %w", err) }
					pr, err := r.d.GH.View(ctx, record.PRURL)
					if err != nil { return fmt.Errorf("cannot verify the approved review head: %w", err) }
					if pr.State == "OPEN" && r.Require(ctx, run, domain.RunRepo{Repo: record.Repo, PRURL: record.PRURL}, pr.HeadRefOID) == nil {
						state = "success"
						statusHead = pr.HeadRefOID
					}
				}
				if err := r.d.GH.SetDocumentReviewStatus(ctx, record.PRURL, statusHead, state); err != nil {
					reportErr = err
				} else {
					record.StatusReported = true
				}
			} else {
				record.StatusReported = true
			}
			if err := r.store.Save(record, false); err != nil { return err }
		}
		if record.Delivered { continue }
		line := fmt.Sprintf("Document review %s for %s/%s at %s; decision and comments: %s; preserve product and QA ownership rules.", record.Decision, record.IssueKey, record.Repo, record.SHA, filepath.Join(record.Dir, "review.json"))
		if record.Decision == reviewInterrupted {
			line = fmt.Sprintf("Document review of %s/%s at %s was interrupted by a service restart before the owner decided; start it again for the same commit with autopilot local-review (or the PR review), and keep waiting for the owner.", record.IssueKey, record.Repo, record.SHA)
		} else if localOnly {
			line = fmt.Sprintf("Local review feedback on %s: %s", record.IssueKey, line)
		} else if record.Decision == "annotated" {
			line = fmt.Sprintf("PR feedback on %s: run the follow-up loop; %s", record.PRURL, line)
		}
		if record.Decision == "annotated" {
			if err := r.d.Runs.MarkOwnerRound(ctx, record.IssueKey, time.Now()); err != nil {
				return err
			}
		}
		if err := r.d.Waker.Deliver(ctx, record.IssueKey, line); err != nil {
			return fmt.Errorf("cannot deliver document review feedback to the same run: %w", err)
		}
		record.Delivered = true
		if err := r.store.Save(record, false); err != nil {
			return err
		}
	}
	return reportErr
}

func (r *DocumentReviews) Prepare(ctx context.Context, run domain.Run, repo domain.RunRepo, head string) (bool, error) {
	project, err := runProject(r.d.Registry, run)
	if err != nil { return true, err }
	configured, ok := project.Repo(repo.Repo)
	if !ok { return true, errors.New("review repo is outside the project") }
	if configured.Review.Mode == "local" {
		if err := r.Require(ctx, run, repo, head); err != nil { return true, err }
		if err := r.d.GH.SetDocumentReviewStatus(ctx, repo.PRURL, head, "success"); err != nil { return true, err }
		return false, nil
	}
	if !configured.Review.Enabled() { return false, nil }
	files, err := r.requiredFiles(ctx, configured, repo.PRURL)
	if err != nil { return true, err }
	state := "pending"
	if len(files) == 0 || r.Require(ctx, run, repo, head) == nil { state = "success" }
	if err := r.d.GH.SetDocumentReviewStatus(ctx, repo.PRURL, head, state); err != nil { return true, err }
	return state != "success", nil
}

func (r *DocumentReviews) Require(ctx context.Context, run domain.Run, repo domain.RunRepo, head string) error {
	project, err := runProject(r.d.Registry, run)
	if err != nil {
		return err
	}
	configured, ok := project.Repo(repo.Repo)
	if !ok {
		return errors.New("cannot authorize review for a repo outside the project")
	}
	if configured.Review.Mode == "local" {
		current, policy, checkout, sha, err := r.localTarget(ctx, run.IssueKey, repo.Repo, head)
		if err != nil {
			return err
		}
		if r.d.GH == nil {
			return errors.New("cannot verify local publication scope without the PR reader")
		}
		pr, err := r.d.GH.View(ctx, repo.PRURL)
		if err != nil {
			return fmt.Errorf("cannot pin local publication scope: %w", err)
		}
		if pr.State != "OPEN" || pr.HeadRefOID != sha || pr.BaseRefName != policy.DefaultBranch || pr.BaseRefOID == "" {
			return errors.New("local publication requires the current open PR head and configured base branch")
		}
		return r.requireLocalScope(ctx, localReviewScopeData{Run: current, Repo: policy, Checkout: checkout, Head: sha, Base: pr.BaseRefOID})
	}
	if !configured.Review.Enabled() {
		return nil
	}
	files, err := r.requiredFiles(ctx, configured, repo.PRURL)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	current, err := r.store.Current(run.IssueKey, repo.Repo)
	if err != nil {
		return fmt.Errorf("document review approval is required before merge: %w", err)
	}
	if current.Decision != "approved" || current.SHA != head && !slices.Contains(current.EquivalentHeads, head) || current.PRURL != repo.PRURL || len(current.Documents) != len(files) {
		return errors.New("document review approval does not cover this exact PR head; request a new review before merge")
	}
	if err := r.recorded(ctx, current, domain.ReviewApproved); err != nil {
		return fmt.Errorf("document review approval is not recorded by the service; request a new review before merge: %w", err)
	}
	if err := r.coversHead(ctx, current, head); err != nil {
		return fmt.Errorf("document review approval does not cover this exact PR head; request a new review before merge: %w", err)
	}
	for _, file := range files {
		if !slices.ContainsFunc(current.Documents, func(doc domain.ReviewedDocument) bool { return doc.Path == file }) {
			return errors.New("document review approval does not cover every changed document")
		}
	}
	return nil
}

func (r *DocumentReviews) Run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	defer func() {
		r.mu.Lock()
		var keys []domain.DocumentReview
		for _, live := range r.live {
			if live.end == "" { live.end = endShutdown }
			keys = append(keys, live.record)
		}
		r.mu.Unlock()
		for _, record := range keys {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := r.Stop(closeCtx, record.IssueKey, record.Repo); err != nil { log.Error().Err(err).Msg("cannot close document review") }
			cancel()
		}
	}()
	for {
		r.maintain(ctx)
		if err := r.Deliver(ctx); err != nil && ctx.Err() == nil { log.Warn().Err(err).Msg("document review feedback remains pending") }
		select {
		case <-ctx.Done(): return
		case <-ticker.C:
		}
	}
}
