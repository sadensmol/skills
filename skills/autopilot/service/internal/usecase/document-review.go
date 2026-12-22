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

type IDocumentReviewSlack interface {
	IStatusSlack
	Reply(ctx context.Context, channelID, threadTS, ts string) (slackpost.Message, error)
}

type DocumentReviewsData struct {
	Dir string
	Workspace string
	Registry config.Registry
	Runs ITestRuns
	Slots ITestSlots
	GH IDocumentReviewGit
	Slack IDocumentReviewSlack
	Waker IRunWaker
	Bin string
	Background context.Context
	OpenTunnel func(context.Context, string) (string, error)
}

type liveDocumentReview struct {
	record domain.DocumentReview
	session *plannotator.Session
	cancel context.CancelFunc
	done chan struct{}
	// interrupted marks a review that the service shutdown closed, not the owner
	interrupted bool
}

// reviewInterrupted is the decision of a review that ended with the service before the owner decided.
const reviewInterrupted = "interrupted"

// relaunchable reports whether an unchanged review must start again: the service ended it before the owner decided.
func (r *DocumentReviews) relaunchable(current domain.DocumentReview) bool {
	return current.Decision == reviewInterrupted && r.live[current.ID] == nil
}

type DocumentReviews struct {
	d DocumentReviewsData
	store *repository.DocumentReview
	mu sync.Mutex
	live map[string]*liveDocumentReview
}

func NewDocumentReviews(d DocumentReviewsData) *DocumentReviews {
	return &DocumentReviews{d: d, store: repository.NewDocumentReview(d.Dir), live: map[string]*liveDocumentReview{}}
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
	if unchanged && !r.relaunchable(current) {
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
}

func (r *DocumentReviews) launch(ctx context.Context, d documentReviewLaunch) (domain.DocumentReview, error) {
	run, repo, record, documents := d.run, d.repo, d.record, d.documents
	if err := r.store.Save(record, true); err != nil {
		return domain.DocumentReview{}, err
	}
	if !record.Local {
		if err := r.d.GH.SetDocumentReviewStatus(ctx, record.PRURL, record.SHA, "pending"); err != nil { return domain.DocumentReview{}, err }
	}
	reviewCtx, cancel := context.WithCancel(r.d.Background)
	url, err := r.d.OpenTunnel(reviewCtx, fmt.Sprintf("http://127.0.0.1:%d", repo.Review.Port))
	if err != nil {
		cancel()
		record.Decision, record.Feedback = "failed", "could not open the local review tunnel"
		if saveErr := r.store.Save(record, false); saveErr != nil { log.Error().Err(saveErr).Msg("cannot preserve the failed document review") }
		return domain.DocumentReview{}, fmt.Errorf("cannot open the review tunnel: %w", err)
	}
	session, err := plannotator.Start(reviewCtx, plannotator.StartData{
		Bin: r.d.Bin, Dir: record.Dir, Documents: documents, Port: repo.Review.Port, URL: url,
		Title: fmt.Sprintf("%s / %s / %s", record.IssueKey, record.Repo, record.SHA),
	})
	if err != nil {
		cancel()
		record.Decision, record.Feedback = "failed", "Plannotator did not start; see the review process log"
		if saveErr := r.store.Save(record, false); saveErr != nil { log.Error().Err(saveErr).Msg("cannot preserve the failed document review") }
		return domain.DocumentReview{}, err
	}
	var images []string
	for _, asset := range record.Assets { images = append(images, asset.Snapshot) }
	if err := session.VerifyAssets(ctx, images); err != nil {
		cancel()
		session.Wait()
		record.Decision, record.Feedback = "failed", "review images did not pass endpoint verification"
		if saveErr := r.store.Save(record, false); saveErr != nil { log.Error().Err(saveErr).Msg("cannot preserve image verification failure") }
		return domain.DocumentReview{}, err
	}
	record.Decision, record.URL = "open", url
	if err := r.store.Save(record, false); err != nil {
		cancel()
		session.Wait()
		return domain.DocumentReview{}, err
	}
	live := &liveDocumentReview{record: record, session: session, cancel: cancel, done: make(chan struct{})}
	r.live[record.ID] = live
	go r.finish(live)
	if err := r.d.Slack.Thread(ctx, run.ChannelID, run.ThreadTS, fmt.Sprintf("Review the draft at %s\nReviewed commit: %s\nApprove only when this version is ready. Comments return to this run.", url, record.SHA)); err != nil {
		return record, fmt.Errorf("review started, but its Slack link could not be posted: %w", err)
	}
	return record, nil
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

func (r *DocumentReviews) finish(live *liveDocumentReview) {
	err := live.session.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	defer close(live.done)
	live.cancel()
	record := live.record
	result, readErr := os.ReadFile(filepath.Join(record.Dir, "result.json"))
	var outcome struct { Decision string `json:"decision"`; Feedback string `json:"feedback"` }
	record.Decision, record.Feedback = "dismissed", "review ended without explicit approval; preserved drafts remain in the review folder"
	if readErr == nil && json.Unmarshal(result, &outcome) == nil {
		switch outcome.Decision {
		case "approved", "annotated", "dismissed":
			record.Decision, record.Feedback = outcome.Decision, outcome.Feedback
		}
	}
	if record.Decision == "dismissed" && live.interrupted && readErr != nil {
		record.Decision, record.Feedback = reviewInterrupted, "the service restarted before the owner decided; preserved drafts remain in the review folder"
	}
	if record.Decision == "approved" && err != nil {
		record.Decision, record.Feedback = "failed", "Plannotator approval did not exit successfully"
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
	if err := r.store.Save(record, false); err != nil {
		log.Error().Err(err).Msg("cannot preserve the document review outcome")
	}
	delete(r.live, record.ID)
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
			live.interrupted = true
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
		if err := r.Deliver(ctx); err != nil && ctx.Err() == nil { log.Warn().Err(err).Msg("document review feedback remains pending") }
		select {
		case <-ctx.Done(): return
		case <-ticker.C:
		}
	}
}
