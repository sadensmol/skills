package tests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const reviewedArticle = "content/article.md"
const reviewedContent = "# A draft\n\nThe owner reviews this version.\n"
const reviewMember = "U-MEMBER"

type documentReviewGit struct {
	head string
	base string
	files []string
	merges []string
	statuses []string
	statusFails bool
}

func (g *documentReviewGit) View(context.Context, string) (gh.PullRequest, error) {
	return gh.PullRequest{State: "OPEN", HeadRefOID: g.head, BaseRefName: "main", BaseRefOID: g.base, Mergeable: "MERGEABLE"}, nil
}

func (g *documentReviewGit) Files(context.Context, string) ([]string, error) {
	return g.files, nil
}

func (g *documentReviewGit) SetDocumentReviewStatus(_ context.Context, _, sha, state string) error {
	if g.statusFails { return fmt.Errorf("GitHub status endpoint is unavailable") }
	g.statuses = append(g.statuses, fmt.Sprintf("%s:%s", sha, state))
	return nil
}

func (g *documentReviewGit) MergeMethod(context.Context, gh.PRRef) (string, error) { return "--merge", nil }
func (g *documentReviewGit) Merge(_ context.Context, d gh.MergeData) error {
	if d.HeadSHA != g.head { return fmt.Errorf("PR head changed") }
	g.merges = append(g.merges, d.HeadSHA)
	return nil
}
func (g *documentReviewGit) ReviewComments(context.Context, gh.PRRef) ([]gh.ReviewComment, error) { return nil, nil }
func (g *documentReviewGit) DeleteBranch(context.Context, gh.PRRef, string) error { return nil }
func (g *documentReviewGit) SetBase(context.Context, gh.PRRef, string) error { return nil }

type DocumentReviewTestSuite struct {
	*statusBase
	fixture *PRTestTestSuite
	reviews *usecase.DocumentReviews
	reviewDir string
	reviewConfig config.Registry
	reviewGit *documentReviewGit
	reviewBin string
	tunnelStopped chan struct{}
	linkMu sync.Mutex
	links []chan struct{}
	tunnelErr error
}

func TestDocumentReviewTestSuite(t *testing.T) {
	suite.Run(t, &DocumentReviewTestSuite{statusBase: new(statusBase)})
}

func (s *DocumentReviewTestSuite) SetupSuite() {
	git := &PRTestTestSuite{}
	git.SetT(s.T())
	documentReviewSeed = seedPRRepo(s.T().TempDir(), git.git, true)
	head, err := exec.Command("git", "-C", documentReviewSeed.origin, "rev-parse", "refs/pull/7/head").Output()
	s.Require().NoError(err)
	documentReviewHead = strings.TrimSpace(string(head))
}

func (s *DocumentReviewTestSuite) TearDownSuite() {
	documentReviewSeed = nil
}

var (
	documentReviewSeed *prRepoSeed
	documentReviewHead string
)

func (s *DocumentReviewTestSuite) SetupTest() {
	prSeed = documentReviewSeed
	s.fixture = new(PRTestTestSuite)
	s.fixture.SetT(s.T())
	s.fixture.SetupTest()
	s.statusBase = &s.fixture.statusBase
	s.reviewGit = &documentReviewGit{head: documentReviewHead, files: []string{reviewedArticle}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	s.Require().NoError(err)
	port := listener.Addr().(*net.TCPAddr).Port
	s.Require().NoError(listener.Close())
	s.reviewConfig = s.fixture.registry(s.fixture.appTest())
	s.reviewConfig.Projects[0].Repos[0].Review = config.RepoReview{Paths: []string{"content/"}, Port: port}
	s.reviewDir = s.T().TempDir()
	s.reviewBin = filepath.Join(s.T().TempDir(), "plannotator")
	s.Require().NoError(os.WriteFile(s.reviewBin, []byte("#!/bin/sh\nexec \"$AUTOPILOT_REVIEW_TEST_BINARY\" -test.run=^TestDocumentReviewProcess$ -- \"$@\"\n"), 0o700))
	bin, err := os.Executable()
	s.Require().NoError(err)
	s.T().Setenv("AUTOPILOT_REVIEW_TEST_BINARY", bin)
	s.T().Setenv("AUTOPILOT_FAKE_PLANNOTATOR", "1")
	s.tunnelStopped = make(chan struct{})
	s.linkMu.Lock()
	s.links = nil
	s.linkMu.Unlock()
	s.reviews = s.newReviews()
}

func (s *DocumentReviewTestSuite) startPRPreview() {
	d := s.fixture.testerData("acme", s.reviewConfig)
	d.GH, d.Reviews = s.reviewGit, s.reviews
	tester := usecase.NewPRTest(d)
	s.fixture.click(tester)
	tester.Wait()
	s.Require().Equal(usecase.TestReady, s.fixture.settled(tester).Phase)
}

func (s *DocumentReviewTestSuite) newReviews() *usecase.DocumentReviews {
	return usecase.NewDocumentReviews(s.reviewsData())
}

func (s *DocumentReviewTestSuite) reviewsData() usecase.DocumentReviewsData {
	d := usecase.DocumentReviewsData{
		Dir: s.reviewDir, Workspace: "acme", Registry: s.reviewConfig, Runs: s.runs, Slots: testslot.New(s.fixture.slots),
		GH: s.reviewGit, Slack: slackpost.NewPoster(s.slack.API()), Waker: s.newWaker(), Bin: s.reviewBin, Background: s.Ctx,
		Events: repository.NewDocumentReviewEvent(s.DB),
		OpenTunnel: func(ctx context.Context, _ string) (string, error) {
			if s.tunnelErr != nil { return "", s.tunnelErr }
			stopped := make(chan struct{})
			s.tunnelStopped = stopped
			go func() { <-ctx.Done(); close(stopped) }()
			return "https://review.example", nil
		},
	}
	if s.reviewConfig.Projects[0].Repos[0].Review.Mode == "local" { d.Slots = nil }
	return d
}

func (s *DocumentReviewTestSuite) localDraft(withImage bool) (string, string, []byte) {
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, prRepo, "", s.Clock.Now()))
	origin, err := exec.Command("git", "-C", filepath.Join(s.fixture.workspace, prRepo), "remote", "get-url", "origin").Output()
	s.Require().NoError(err)
	checkout := filepath.Join(s.base, prRepo)
	s.fixture.git(s.base, "clone", "--quiet", strings.TrimSpace(string(origin)), checkout)
	s.fixture.git(checkout, "checkout", "--quiet", s.reviewGit.head)
	s.fixture.git(checkout, "remote", "remove", "origin")
	base, err := exec.Command("git", "-C", checkout, "rev-parse", "refs/heads/main").Output()
	s.Require().NoError(err)
	s.reviewGit.base = strings.TrimSpace(string(base))
	var picture []byte
	if withImage {
		img := image.NewRGBA(image.Rect(0, 0, 8, 4))
		img.Set(0, 0, color.RGBA{R: 255, A: 255})
		var data bytes.Buffer
		s.Require().NoError(jpeg.Encode(&data, img, nil))
		picture = data.Bytes()
		s.Require().NoError(os.MkdirAll(filepath.Join(checkout, "static", "images"), 0o700))
		s.Require().NoError(os.WriteFile(filepath.Join(checkout, "static", "images", "frame.jpg"), picture, 0o600))
		s.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("# Local draft\n\n![Full frame](/images/frame.jpg)\n"), 0o600))
		s.fixture.git(checkout, "add", reviewedArticle, "static/images/frame.jpg")
		s.fixture.git(checkout, "commit", "--quiet", "-m", "local draft with full-frame image")
	}
	head, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
	s.Require().NoError(err)
	s.reviewConfig.Projects[0].Repos[0].Review.Mode = "local"
	s.reviewConfig.Projects[0].Repos[0].Review.AssetRoot = "static"
	s.reviewConfig.Projects[0].Repos[0].Test = config.RepoTest{}
	s.reviews = s.newReviews()
	return checkout, strings.TrimSpace(string(head)), picture
}

func (s *DocumentReviewTestSuite) nativeApprovalFiles(checkout, head string) usecase.AdoptLocalReviewData {
	dir := s.T().TempDir()
	product, err := os.ReadFile(filepath.Join(checkout, reviewedArticle))
	s.Require().NoError(err)
	copyBody := strings.ReplaceAll(string(product), "](/images/frame.jpg)", "](images/frame.jpg)")
	copyBody = fmt.Sprintf("<!-- Local transport note only. -->\n\n%s", copyBody)
	document := filepath.Join(dir, "review.md")
	s.Require().NoError(os.WriteFile(document, []byte(copyBody), 0o600))
	s.Require().NoError(os.MkdirAll(filepath.Join(dir, "images"), 0o700))
	image, err := os.ReadFile(filepath.Join(checkout, "static", "images", "frame.jpg"))
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(filepath.Join(dir, "images", "frame.jpg"), image, 0o600))
	result := filepath.Join(dir, "result.json")
	s.Require().NoError(os.WriteFile(result, []byte(`{"decision":"approved","feedback":"Retain the owner's native approval note."}`), 0o600))
	dataDir := filepath.Join(dir, "persistent-data")
	s.Require().NoError(os.MkdirAll(dataDir, 0o700))
	s.Require().NoError(os.WriteFile(filepath.Join(dataDir, "comments.json"), []byte(`{"comment":"Keep these native comments"}`), 0o600))
	digest := fmt.Sprintf("%x", sha256.Sum256(product))
	binding := map[string]any{"issue": string(statusRunKey), "mode": "local-only", "local_commit": head, "approved_local_commit": head,
		"product_article": filepath.Join(checkout, reviewedArticle), "product_article_sha256": digest, "approved_product_sha256": digest,
		"review_document": document, "result_file": result, "approval": "approved", "review_process_exited": true, "persistent_data_dir": dataDir}
	body, err := json.Marshal(binding)
	s.Require().NoError(err)
	manifest := filepath.Join(dir, "binding.json")
	s.Require().NoError(os.WriteFile(manifest, body, 0o600))
	exit := 0
	return usecase.AdoptLocalReviewData{Repo: prRepo, Binding: manifest, Result: result, ExitCode: &exit, Reason: "Owner approved the completed native review and explicitly requested publication"}
}

func (s *DocumentReviewTestSuite) localScopeBase() (string, string) {
	checkout, _, picture := s.localDraft(true)
	for file, body := range map[string][]byte{
		"Projects.md": []byte("Existing projects.\n"),
		"Skills.md": []byte("Existing skills.\n"),
		"tests/maintenance_test.go": []byte("Existing maintenance test.\n"),
		"content/other.md": []byte("# Another protected article\n"),
		"shared/frame.jpg": picture,
		reviewedArticle: []byte("# Existing article\n\n![Frame](/images/frame.jpg)\n![Shared](../shared/frame.jpg)\n"),
	} {
		s.Require().NoError(os.MkdirAll(filepath.Dir(filepath.Join(checkout, file)), 0o700))
		s.Require().NoError(os.WriteFile(filepath.Join(checkout, file), body, 0o600))
	}
	baseline := s.commitLocalScope(checkout)
	s.fixture.git(checkout, "update-ref", "refs/heads/main", baseline)
	s.reviewGit.base = baseline
	return checkout, baseline
}

func (s *DocumentReviewTestSuite) commitLocalScope(checkout string) string {
	s.fixture.git(checkout, "add", "--all")
	s.fixture.git(checkout, "commit", "--quiet", "-m", "review scope fixture change")
	head, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
	s.Require().NoError(err)
	s.reviewGit.head = strings.TrimSpace(string(head))
	return s.reviewGit.head
}

func (s *DocumentReviewTestSuite) TestLocalPolicyUnknownScopeFailsClosed() {
	for _, invalid := range []string{"missing base", "unknown PR base", "unrelated PR base", "different PR head", "invalid policy", "unsupported exact path", "empty local paths", "invalid asset root", "base ref advanced"} {
		s.Run(invalid, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, baseline := child.localScopeBase()
			child.Require().NoError(os.WriteFile(filepath.Join(checkout, "Projects.md"), []byte("Maintenance.\n"), 0o600))
			head := child.commitLocalScope(checkout)
			switch invalid {
			case "missing base":
				child.fixture.git(checkout, "update-ref", "-d", "refs/heads/main")
			case "unknown PR base":
				child.reviewGit.base = strings.Repeat("f", 40)
			case "unrelated PR base":
				tree, err := exec.Command("git", "-C", checkout, "rev-parse", fmt.Sprintf("%s^{tree}", baseline)).Output()
				child.Require().NoError(err)
				cmd := exec.Command("git", "-C", checkout, "commit-tree", strings.TrimSpace(string(tree)), "-m", "unrelated root")
				cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
				base, err := cmd.Output()
				child.Require().NoError(err)
				child.reviewGit.base = strings.TrimSpace(string(base))
			case "different PR head":
				child.reviewGit.head = baseline
			case "invalid policy":
				child.reviewConfig.Projects[0].Repos[0].Review.Paths = []string{"../content/"}
			case "empty local paths":
				child.reviewConfig.Projects[0].Repos[0].Review.Paths = nil
			case "unsupported exact path":
				child.reviewConfig.Projects[0].Repos[0].Review.Paths = []string{"content"}
			case "invalid asset root":
				child.reviewConfig.Projects[0].Repos[0].Review.AssetRoot = "../assets"
			case "base ref advanced":
				child.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("An unapproved article change.\n"), 0o600))
				head = child.commitLocalScope(checkout)
				child.fixture.git(checkout, "update-ref", "refs/heads/main", head)
			}
			child.reviews = child.newReviews()
			run, err := child.runs.FindByKey(child.Ctx, statusRunKey)
			child.Require().NoError(err)
			if invalid == "missing base" || invalid == "invalid policy" || invalid == "empty local paths" || invalid == "unsupported exact path" || invalid == "invalid asset root" {
				child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head))
			} else {
				child.Require().Error(child.reviews.Require(child.Ctx, run, domain.RunRepo{Repo: prRepo, PRURL: prURL}, head))
			}
		})
	}
}

func (s *DocumentReviewTestSuite) TestNativeAdoptionRejectsUnapprovedStaleOrDifferentEvidence() {
	for _, invalid := range []string{"dismissed", "failed process", "wrong run", "changed text", "changed image", "changed product", "missing reason"} {
		s.Run(invalid, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, head, _ := child.localDraft(true)
			d := child.nativeApprovalFiles(checkout, head)
			switch invalid {
			case "dismissed": child.Require().NoError(os.WriteFile(d.Result, []byte(`{"decision":"dismissed"}`), 0o600))
			case "failed process": code := 1; d.ExitCode = &code
			case "wrong run": body, err := os.ReadFile(d.Binding); child.Require().NoError(err); child.Require().NoError(os.WriteFile(d.Binding, []byte(strings.ReplaceAll(string(body), string(statusRunKey), "ACM-404")), 0o600))
			case "changed text": child.Require().NoError(os.WriteFile(filepath.Join(filepath.Dir(d.Binding), "review.md"), []byte("Not the approved product draft."), 0o600))
			case "changed image": child.Require().NoError(os.WriteFile(filepath.Join(filepath.Dir(d.Binding), "images", "frame.jpg"), []byte("different bytes"), 0o600))
			case "changed product": child.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("Not the approved article."), 0o600)); child.fixture.git(checkout, "add", reviewedArticle); child.fixture.git(checkout, "commit", "--quiet", "-m", "unreviewed text")
			case "missing reason": d.Reason = ""
			}

			_, err := child.reviews.AdoptLocal(child.Ctx, statusRunKey, d)

			child.Require().Error(err)
			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head))
		})
	}
}

func (s *DocumentReviewTestSuite) threadReply(threadTS, author string, at time.Time) string {
	ts := fmt.Sprintf("%d.%06d", at.Unix(), at.Nanosecond()/1000)
	s.slack.AddReply(statusChannelID, threadTS, ts, fmt.Sprintf(`{"type":"message",%s,"text":"Approved, publish it.","ts":%q,"thread_ts":%q}`, author, ts, threadTS))
	return ts
}

func (s *DocumentReviewTestSuite) TestThreadApprovalRefusesWhatTheOwnerDidNotApprove() {
	tests := []struct {
		name    string
		refusal string
		mutates bool
		arrange func(c *DocumentReviewTestSuite, checkout, head string) (string, string)
	}{
		{"bot message", "", false, func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply(statusThreadTS, `"user":"UBOT","bot_id":"BBOT"`, time.Now().Add(time.Second))
		}},
		{"message outside the run thread", "", false, func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply("1700009000.000100", `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"message older than the review", "", false, func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(-time.Hour))
		}},
		{"changed draft", "", true, func(c *DocumentReviewTestSuite, checkout, _ string) (string, string) {
			c.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("# A changed draft\n"), 0o600))
			c.fixture.git(checkout, "commit", "--quiet", "-am", "unreviewed revision")
			changed, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
			c.Require().NoError(err)
			return strings.TrimSpace(string(changed)), c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"no message ts", "the owner's message ts", false, func(_ *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, ""
		}},
		{"malformed message ts", "invalid slack message ts", false, func(_ *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, "yesterday"
		}},
		{"commit other than the checkout head", "must equal the current local HEAD", false, func(c *DocumentReviewTestSuite, _, _ string) (string, string) {
			return strings.Repeat("a", 40), c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"review snapshot that is gone", "cannot read the page copy", true, func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			state, err := c.reviews.State(statusRunKey, prRepo)
			c.Require().NoError(err)
			c.Require().NoError(os.Remove(state.Documents[0].Snapshot))
			return head, c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"reply that belongs to another thread", "must be a reply in the run thread", false, func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			at := time.Now().Add(time.Second)
			ts := fmt.Sprintf("%d.%06d", at.Unix(), at.Nanosecond()/1000)
			c.slack.AddReply(statusChannelID, statusThreadTS, ts, fmt.Sprintf(`{"type":"message","user":"UOWNER","text":"Approved, publish it.","ts":%q,"thread_ts":"1700009000.000100"}`, ts))
			return head, ts
		}},
	}
	fresh := func() (*DocumentReviewTestSuite, string, string) {
		child := s.childSuite()
		checkout, head, _ := child.localDraft(false)
		_, err := child.reviews.StartLocal(child.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
		child.Require().NoError(err)
		return child, checkout, head
	}
	shared, sharedCheckout, sharedHead := fresh()
	defer shared.TearDownTest()
	for _, tt := range tests {
		s.Run(tt.name, func() {
			child, checkout, head := shared, sharedCheckout, sharedHead
			if tt.mutates {
				child, checkout, head = fresh()
				defer child.TearDownTest()
			}
			child.SetT(s.T())
			sha, ts := tt.arrange(child, checkout, head)

			_, err := child.reviews.ApproveLocalInThread(child.Ctx, statusRunKey, usecase.ThreadApprovalData{Repo: prRepo, SHA: sha, MessageTS: ts})

			child.Require().Error(err)
			if tt.refusal != "" {
				child.Require().ErrorContains(err, tt.refusal)
			}
			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, sha))
		})
	}
}

func (s *DocumentReviewTestSuite) TearDownTest() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.reviews != nil { s.Require().NoError(s.reviews.Stop(ctx, statusRunKey, prRepo)) }
	s.fixture.TearDownTest()
}

func (s *DocumentReviewTestSuite) approval(head string) error {
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	return s.reviews.Require(s.Ctx, run, domain.RunRepo{Repo: prRepo, PRURL: prURL}, head)
}

func (s *DocumentReviewTestSuite) decide(decision, feedback string) {
	port := s.reviewConfig.Projects[0].Repos[0].Review.Port
	endpoint := "feedback"
	if decision == "approved" { endpoint = "approve" }
	if decision == "dismissed" { endpoint = "exit" }
	body, err := json.Marshal(map[string]string{"feedback": feedback})
	s.Require().NoError(err)
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/api/%s", port, endpoint), "application/json", strings.NewReader(string(body)))
	s.Require().NoError(err)
	s.Require().NoError(resp.Body.Close())
	s.Equal(http.StatusOK, resp.StatusCode)
	settled := s.Eventually(func() bool {
		r, err := s.reviews.State(statusRunKey, prRepo)
		return err == nil && r.Decision != "open" && r.Decision != "starting"
	}, 5*time.Second, 10*time.Millisecond)
	if !settled {
		record, err := s.reviews.State(statusRunKey, prRepo)
		s.T().Logf("review state read error: %v; decision=%s", err, record.Decision)
		for _, name := range []string{"process.log", "result.json", "review.json"} {
			body, err := os.ReadFile(filepath.Join(record.Dir, name))
			s.T().Logf("%s: %s (read error: %v)", name, body, err)
		}
		s.Require().True(settled)
	}
}

func (s *DocumentReviewTestSuite) TestApprovalIsRequiredAndBindsToExactPreviewPathAndHead() {
	s.startPRPreview()
	s.Require().Error(s.approval(s.reviewGit.head))
	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal(s.reviewGit.head, record.SHA)
	s.Require().Len(record.Documents, 1)
	s.Equal(reviewedArticle, record.Documents[0].Path)
	s.Equal("https://review.example", record.URL)
	s.Contains(s.fixture.lastPost(), "https://review.example")
	s.Require().Error(s.approval(s.reviewGit.head))

	s.decide("approved", "")

	s.Require().NoError(s.approval(s.reviewGit.head))
	s.Require().Error(s.approval("a-newer-head"))
	s.reviewGit.files = append(s.reviewGit.files, "content/another.md")
	s.Require().Error(s.approval(s.reviewGit.head))
	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	s.Equal([]string{fmt.Sprintf("%s:pending", record.SHA), fmt.Sprintf("%s:failure", record.SHA)}, s.reviewGit.statuses)
	s.Contains(s.inboxText(), "Document review approved")
	s.Contains(s.inboxText(), record.SHA)
	s.Contains(s.inboxText(), filepath.Join(record.Dir, "review.json"))
}

func (s *DocumentReviewTestSuite) TestDismissalAndEditedSnapshotNeverApprove() {
	s.startPRPreview()
	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("dismissed", "")
	s.Require().Error(s.approval(s.reviewGit.head))
	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	again, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal(record.ID, again.ID)
	s.Equal("dismissed", again.Decision)
}

func (s *DocumentReviewTestSuite) TestMergeCannotBypassApprovalOrMergeANewerHead() {
	s.startPRPreview()
	merger := usecase.NewPRMerge(usecase.PRMergeData{
		GH: s.reviewGit, OwnerID: statusOwnerID, Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs,
		Reviews: s.reviews, Now: s.Clock.Now,
	})
	click := controllerslack.MergeClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}
	s.Require().Error(merger.Merge(s.Ctx, click))
	s.Empty(s.reviewGit.merges)
	_, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("approved", "")

	s.Require().NoError(merger.Merge(s.Ctx, click))

	s.Equal([]string{s.reviewGit.head}, s.reviewGit.merges)
	s.reviewGit.head = "a-newer-pr-head"
	s.Require().Error(merger.Merge(s.Ctx, click))
	s.Len(s.reviewGit.merges, 1)
}

func (s *DocumentReviewTestSuite) TestAutoMergeRegistrationDefersToDocumentReview() {
	s.startPRPreview()
	registry := s.reviewConfig
	registry.Projects[0].AutoMerge = true
	merger := usecase.NewPRMerge(usecase.PRMergeData{
		GH: s.reviewGit, Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs, Reviews: s.reviews, Now: s.Clock.Now,
	})
	open := usecase.NewPROpen(usecase.PROpenData{
		Registry: registry, GH: s.reviewGit, OwnerID: statusOwnerID, Slack: slackpost.NewPoster(s.slack.API()),
		Runs: s.runs, Verdicts: repository.NewVerdict(s.DB), Guard: s.newAsk(), Merger: merger, Reviews: s.reviews, Now: s.Clock.Now,
	})

	s.Require().NoError(open.Open(s.Ctx, statusRunKey, prURL))

	s.Empty(s.reviewGit.merges)
	s.Contains(s.fixture.lastPost(), "PR ready")
	s.Equal([]string{fmt.Sprintf("%s:pending", s.reviewGit.head)}, s.reviewGit.statuses)
}

func (s *DocumentReviewTestSuite) reviewClick(record domain.DocumentReview, approve bool) controllerslack.ReviewClick {
	return controllerslack.ReviewClick{IssueKey: string(statusRunKey), ReviewID: record.ID, UserID: reviewMember, ChannelID: statusChannelID, MessageTS: s.firstCardTS(record.ID), Approve: approve}
}

func (s *DocumentReviewTestSuite) refusedClick(c controllerslack.ReviewClick) {
	if err := s.reviews.Decide(s.Ctx, c); err != nil { s.T().Logf("refused review click: %v", err) }
}

func (s *DocumentReviewTestSuite) startLocalReview(head string) domain.DocumentReview {
	record, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)
	return record
}

func (s *DocumentReviewTestSuite) localState() domain.DocumentReview {
	state, err := s.reviews.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	return state
}

func reviewButtons(blocks string) []string {
	var parsed []map[string]any
	if json.Unmarshal([]byte(blocks), &parsed) != nil { return nil }
	var buttons []string
	for _, block := range parsed {
		elements, _ := block["elements"].([]any)
		if accessory, ok := block["accessory"]; ok { elements = append(elements, accessory) }
		for _, element := range elements {
			button, _ := element.(map[string]any)
			action, _ := button["action_id"].(string)
			value, _ := button["value"].(string)
			if action == slackpost.LocalReviewApproveAction || action == slackpost.LocalReviewChangesAction {
				buttons = append(buttons, fmt.Sprintf("%s %s", action, value))
			}
		}
	}
	return buttons
}

func blockTexts(blocks string) string {
	var parsed any
	if json.Unmarshal([]byte(blocks), &parsed) != nil { return "" }
	var texts strings.Builder
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			for key, value := range n {
				if text, ok := value.(string); ok && key == "text" { fmt.Fprintf(&texts, "%s\n", text) }
				walk(value)
			}
		case []any:
			for _, value := range n { walk(value) }
		}
	}
	walk(parsed)
	return texts.String()
}

func (s *DocumentReviewTestSuite) reviewMessage(ts string) SlackPost {
	for _, post := range s.slack.Posts() {
		if ts == "" || post.TS != ts { continue }
		for _, update := range s.slack.Updates() {
			if update.Channel == post.Channel && update.TS == post.TS { post.Text, post.Blocks = update.Text, update.Blocks }
		}
		return post
	}
	return SlackPost{}
}

func (s *DocumentReviewTestSuite) reviewCards(from int, id string) []SlackPost {
	var cards []SlackPost
	for _, post := range s.slack.Posts()[from:] {
		for _, button := range reviewButtons(post.Blocks) {
			if strings.HasSuffix(button, fmt.Sprintf(" %s %s", statusRunKey, id)) { cards = append(cards, post); break }
		}
	}
	return cards
}

func (s *DocumentReviewTestSuite) firstCardTS(id string) string {
	cards := s.reviewCards(0, id)
	if len(cards) == 0 { return "" }
	return cards[0].TS
}

func (s *DocumentReviewTestSuite) closedWith(ts string, words ...string) bool {
	message := s.reviewMessage(ts)
	if message.TS == "" || len(reviewButtons(message.Blocks)) != 0 || blockTexts(message.Blocks) == "" { return false }
	shown := fmt.Sprintf("%s\n%s", message.Text, blockTexts(message.Blocks))
	for _, word := range words {
		if !strings.Contains(strings.ToLower(shown), strings.ToLower(word)) { return false }
	}
	return true
}

func (s *DocumentReviewTestSuite) TestSlackApproveClickApprovesTheExactReviewedCommitAndClosesItsButtons() {
	_, head, _ := s.localDraft(true)
	record := s.startLocalReview(head)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	click := s.reviewClick(record, true)

	s.Require().NoError(s.reviews.Decide(s.Ctx, click))

	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	state := s.localState()
	s.Equal(record.ID, state.ID)
	s.Equal(head, state.SHA)
	s.Equal("approved", state.Decision)
	s.Equal(reviewMember, state.DecidedBy)
	s.Equal("slack", state.DecidedIn)
	s.Eventually(func() bool { return s.closedWith(click.MessageTS, "Approved by", reviewMember) }, 5*time.Second, 20*time.Millisecond)
	s.Eventually(func() bool {
		inbox := s.inboxText()
		return strings.Contains(inbox, fmt.Sprintf("Local review feedback on %s", statusRunKey)) && strings.Contains(inbox, "approved") && strings.Contains(inbox, head)
	}, 5*time.Second, 20*time.Millisecond)
}

func (s *DocumentReviewTestSuite) TestDecidedReviewClosesEachCardOnceWhileAnotherCardStaysOpen() {
	// a closed card of a review was rewritten on every maintain tick while another card of the review failed to close
	const brokenTS = "1700009999.000001"
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	click := s.reviewClick(record, true)
	stored := s.localState()
	stored.Messages = append(stored.Messages, brokenTS)
	s.storeReview(stored)
	s.slack.AddReply(statusChannelID, statusThreadTS, brokenTS, fmt.Sprintf(`{"type":"message","user":"UBOT","ts":%q,"text":"Review ready","blocks":[`+
		`{"type":"section","text":{"type":"mrkdwn","text":"Review ready"}},`+
		`{"type":"actions","elements":[{"type":"button","action_id":"approve","text":{"type":"plain_text","text":"Approve"}}]}]}`, brokenTS))
	updatesOf := func(ts string) int {
		n := 0
		for _, update := range s.slack.Updates() {
			if update.TS == ts { n++ }
		}
		return n
	}
	s.Require().NoError(s.reviews.Decide(s.Ctx, click))
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.reviews.Run(ctx) }()

	s.Eventually(func() bool { return updatesOf(brokenTS) >= 2 }, 10*time.Second, 20*time.Millisecond)
	cancel()
	<-done

	s.True(s.closedWith(click.MessageTS, "Approved by", reviewMember))
	s.Equal(1, updatesOf(click.MessageTS))
	s.False(s.localState().ButtonsClosed)
}

func (s *DocumentReviewTestSuite) TestClickFromAnotherChannelRunOrReviewRecordsNothingAndKeepsTheButtons() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	valid := s.reviewClick(record, true)
	otherChannel, otherRun, otherReview := valid, valid, valid
	otherChannel.ChannelID = "C9"
	otherRun.IssueKey = "ACM-404"
	otherReview.ReviewID = "an-unknown-review"

	for _, click := range []controllerslack.ReviewClick{otherChannel, otherRun, otherReview} { s.refusedClick(click) }

	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Equal("open", s.localState().Decision)
	s.Len(reviewButtons(s.reviewMessage(valid.MessageTS).Blocks), 2)
	s.Require().NoError(s.reviews.Decide(s.Ctx, valid))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestApproveClickWhileTheCheckoutIsDirtyRecordsNothing() {
	checkout, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	click := s.reviewClick(record, true)
	s.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("An uncommitted edit.\n"), 0o600))

	s.refusedClick(click)

	s.Equal("open", s.localState().Decision)
	s.Empty(s.localState().DecidedBy)
	s.Eventually(func() bool { return s.closedWith(click.MessageTS, "changed") }, 5*time.Second, 20*time.Millisecond)
	s.fixture.git(checkout, "checkout", "--", reviewedArticle)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func TestDocumentReviewProcess(t *testing.T) {
	if os.Getenv("AUTOPILOT_FAKE_PLANNOTATOR") != "1" { return }
	var args []string
	for i, arg := range os.Args { if arg == "--" { args = os.Args[i+1:]; break } }
	if len(args) == 1 && args[0] == "--version" { fmt.Println("plannotator 0.29.29"); os.Exit(0) }
	if len(args) == 0 || args[0] != "annotate" { os.Exit(2) }
	var docs []string
	result := ""
	for i := 1; i < len(args); i++ {
		if args[i] == "--result-file" { i++; result = args[i]; continue }
		if args[i] == "--title" { i++; continue }
		if !strings.HasPrefix(args[i], "--") { docs = append(docs, args[i]) }
	}
	launch, _ := json.Marshal(map[string]string{"browser": os.Getenv("PLANNOTATOR_BROWSER"), "share": os.Getenv("PLANNOTATOR_SHARE"), "agterm": os.Getenv("AGTERM_ENABLED")})
	if os.WriteFile(filepath.Join(filepath.Dir(result), "launch.json"), launch, 0o600) != nil { os.Exit(2) }
	launches, err := os.OpenFile(filepath.Join(filepath.Dir(result), "launches.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil { os.Exit(2) }
	if _, err := fmt.Fprintln(launches, os.Getenv("PLANNOTATOR_DATA_DIR")); err != nil { os.Exit(2) }
	if launches.Close() != nil { os.Exit(2) }
	count, err := os.ReadFile(filepath.Join(filepath.Dir(result), "launches.log"))
	if err != nil { os.Exit(2) }
	if slices.Contains(strings.Fields(os.Getenv("AUTOPILOT_FAKE_PLANNOTATOR_FAIL_LAUNCHES")), strconv.Itoa(strings.Count(string(count), "\n"))) { os.Exit(2) }
	if swap := os.Getenv("AUTOPILOT_FAKE_PLANNOTATOR_SWAP"); swap != "" && len(docs) > 0 {
		if os.Chmod(docs[0], 0o600) != nil || os.WriteFile(docs[0], []byte(swap), 0o600) != nil { os.Exit(2) }
	}
	if decided := os.Getenv("AUTOPILOT_FAKE_PLANNOTATOR_DECIDED"); decided != "" {
		body, _ := json.Marshal(map[string]string{"decision": decided})
		if os.WriteFile(result, body, 0o600) != nil { os.Exit(2) }
		if decided == "approved" { os.Exit(0) }
		os.Exit(1)
	}
	port, _ := strconv.Atoi(os.Getenv("PLANNOTATOR_PORT"))
	decisions := make(chan map[string]string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/plan", func(w http.ResponseWriter, _ *http.Request) { json.NewEncoder(w).Encode(map[string]any{"gate": true, "filePath": docs[0], "bundle": docs}) })
	mux.HandleFunc("/api/draft", func(w http.ResponseWriter, _ *http.Request) {
		if os.Getenv("AUTOPILOT_FAKE_PLANNOTATOR_NO_DRAFT") == "1" { w.WriteHeader(http.StatusNoContent); return }
		json.NewEncoder(w).Encode(map[string]any{"annotations": []map[string]string{{"text": "unsent owner comment"}}}) })
	mux.HandleFunc("/api/image", func(w http.ResponseWriter, req *http.Request) { http.ServeFile(w, req, req.URL.Query().Get("path")) })
	for _, decision := range []string{"approve", "feedback", "exit", "tab-close"} {
		mux.HandleFunc(fmt.Sprintf("/api/%s", decision), func(w http.ResponseWriter, req *http.Request) {
			var body map[string]string
			json.NewDecoder(req.Body).Decode(&body)
			outcome := map[string]string{"decision": "annotated", "feedback": body["feedback"]}
			if decision == "approve" { outcome["decision"] = "approved" }
			if decision == "exit" { outcome["decision"] = "dismissed" }
			if decision == "tab-close" { outcome["decision"], outcome["closedBy"] = "dismissed", "tab" }
			json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			decisions <- outcome
		})
	}
	server := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", port), Handler: mux, ReadHeaderTimeout: time.Second}
	go server.ListenAndServe()
	outcome := <-decisions
	body, _ := json.Marshal(outcome)
	if os.WriteFile(result, body, 0o600) != nil { os.Exit(2) }
	server.Shutdown(context.Background())
	if outcome["decision"] == "approved" { os.Exit(0) }
	os.Exit(1)
}

const reviewedImage = "static/images/frame.jpg"

func fileDigest(body []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(body))
}

func reviewContentDigest(record domain.DocumentReview) string {
	var lines []string
	for _, doc := range append(append([]domain.ReviewedDocument{}, record.Documents...), record.Assets...) {
		lines = append(lines, fmt.Sprintf("%s\x00%s\n", doc.Path, doc.SHA256))
	}
	slices.Sort(lines)
	return fileDigest([]byte(strings.Join(lines, "")))
}

func (s *DocumentReviewTestSuite) storeReview(record domain.DocumentReview) {
	s.Require().NoError(repository.NewDocumentReview(s.reviewDir).Save(record, true))
}

func (s *DocumentReviewTestSuite) forgeLocalReview(checkout, head, decision string, assets ...string) domain.DocumentReview {
	id := uuid.NewString()
	record := domain.DocumentReview{ID: id, IssueKey: statusRunKey, Repo: prRepo, SHA: head, Local: true, Dir: filepath.Join(s.reviewDir, id), Decision: decision}
	for _, file := range append([]string{reviewedArticle}, assets...) {
		body, err := exec.Command("git", "-C", checkout, "show", fmt.Sprintf("%s:%s", head, file)).Output()
		s.Require().NoError(err)
		snapshot := filepath.Join(record.Dir, "documents", filepath.FromSlash(file))
		s.Require().NoError(os.MkdirAll(filepath.Dir(snapshot), 0o700))
		s.Require().NoError(os.WriteFile(snapshot, body, 0o600))
		doc := domain.ReviewedDocument{Path: file, SHA256: fileDigest(body), Snapshot: snapshot, SnapshotSHA256: fileDigest(body)}
		if file == reviewedArticle {
			record.Documents = append(record.Documents, doc)
		} else {
			record.Assets = append(record.Assets, doc)
		}
	}
	s.storeReview(record)
	return record
}

func (s *DocumentReviewTestSuite) forgePRApproval(decision string) domain.DocumentReview {
	id := uuid.NewString()
	record := domain.DocumentReview{ID: id, IssueKey: statusRunKey, Repo: prRepo, PRURL: prURL, SHA: s.reviewGit.head, Dir: filepath.Join(s.reviewDir, id), Decision: decision}
	snapshot := filepath.Join(record.Dir, "documents", filepath.FromSlash(reviewedArticle))
	s.Require().NoError(os.MkdirAll(filepath.Dir(snapshot), 0o700))
	s.Require().NoError(os.WriteFile(snapshot, []byte(reviewedContent), 0o600))
	record.Documents = []domain.ReviewedDocument{{Path: reviewedArticle, SHA256: fileDigest([]byte(reviewedContent)), Snapshot: snapshot}}
	s.storeReview(record)
	return record
}

func (s *DocumentReviewTestSuite) requireApprovalEvent(record domain.DocumentReview, source domain.ReviewApprovalSource, evidence string) {
	event, err := repository.NewDocumentReviewEvent(s.DB).Find(s.Ctx, record.ID, domain.ReviewApproved)
	s.Require().NoError(err, "the service records the owner approval of review %s", record.ID)
	s.Equal(record.ID, event.ReviewID)
	s.Equal(domain.ReviewApproved, event.Kind)
	s.Equal(statusRunKey, event.IssueKey)
	s.Equal(prRepo, event.Repo)
	s.Equal(record.SHA, event.SHA)
	s.Equal(reviewContentDigest(record), event.ContentSHA256)
	s.Equal(source, event.Source)
	s.Equal(evidence, event.Evidence)
}

func (s *DocumentReviewTestSuite) noApprovalEvent(id string) {
	_, err := repository.NewDocumentReviewEvent(s.DB).Find(s.Ctx, id, domain.ReviewApproved)
	s.ErrorIs(err, domain.ErrNotFound, "review %s has no service approval", id)
}

func (s *DocumentReviewTestSuite) publication(reviews *usecase.DocumentReviews, head string) map[string]error {
	s.reviewGit.head = head
	verdicts := repository.NewVerdict(s.DB)
	s.Require().NoError(verdicts.Save(s.Ctx, domain.Verdict{IssueKey: statusRunKey, Repo: prRepo, SHA: head, Checks: []domain.CheckResult{{Name: "tests-pass", Status: domain.CheckPass}}}, s.Clock.Now()))
	open := usecase.NewPROpen(usecase.PROpenData{Registry: s.reviewConfig, GH: s.reviewGit, Runs: s.runs, Reviews: reviews, Verdicts: verdicts, Guard: s.newAsk(), Slack: slackpost.NewPoster(s.slack.API()), Now: s.Clock.Now})
	results := map[string]error{"publication check": reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head), "PR registration": open.Open(s.Ctx, statusRunKey, prURL)}
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, prRepo, prURL, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRWatch(s.Ctx, statusRunKey, prRepo, domain.PRWatch{State: "open"}, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRCard(s.Ctx, statusRunKey, prRepo, domain.PRCard{}, s.Clock.Now()))
	merger := usecase.NewPRMerge(usecase.PRMergeData{GH: s.reviewGit, Runs: s.runs, Slack: slackpost.NewPoster(s.slack.API()), Reviews: reviews, Verdicts: verdicts, Now: s.Clock.Now})
	results["merge"] = merger.Request(s.Ctx, statusRunKey, prRepo, head)
	return results
}

func (s *DocumentReviewTestSuite) publicationRefused(reviews *usecase.DocumentReviews, head string) {
	for step, err := range s.publication(reviews, head) {
		s.Error(err, "%s must refuse an approval the service did not record", step)
	}
	s.Empty(s.reviewGit.merges)
}

func (s *DocumentReviewTestSuite) childSuite() *DocumentReviewTestSuite {
	child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
	child.SetT(s.T())
	child.SetupTest()
	return child
}

func (s *DocumentReviewTestSuite) TestApprovalWithoutTheServiceRecordFailsClosed() {
	checkout, head, _ := s.localDraft(true)
	d := s.reviewsData()
	d.Events = nil
	reviews := usecase.NewDocumentReviews(d)

	_, err := reviews.AdoptLocal(s.Ctx, statusRunKey, s.nativeApprovalFiles(checkout, head))

	s.Error(err, "an approval that the service cannot record is refused")
	s.Require().Error(reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestStoreOnlyLocalApprovalIsRefusedByCheckRegistrationAndMerge() {
	checkout, head, _ := s.localDraft(true)
	s.forgeLocalReview(checkout, head, "approved", reviewedImage)

	s.publicationRefused(s.reviews, head)
}

func (s *DocumentReviewTestSuite) TestAdoptionDoesNotReuseAForgedAdoptedRecord() {
	checkout, head, _ := s.localDraft(true)
	d := s.nativeApprovalFiles(checkout, head)
	binding, err := os.ReadFile(d.Binding)
	s.Require().NoError(err)
	result, err := os.ReadFile(d.Result)
	s.Require().NoError(err)
	forged := s.forgeLocalReview(checkout, head, "approved", reviewedImage)
	forged.Adoption = &domain.NativeReviewAdoption{BindingFile: d.Binding, BindingSHA256: fileDigest(binding), ResultFile: d.Result, ResultSHA256: fileDigest(result), Reason: d.Reason}
	s.storeReview(forged)

	record, err := s.reviews.AdoptLocal(s.Ctx, statusRunKey, d)

	s.Require().NoError(err)
	s.NotEqual(forged.ID, record.ID, "a forged adopted record is never reused")
	s.requireApprovalEvent(record, domain.ApprovedByAdoption, fileDigest(binding))
}

func (s *DocumentReviewTestSuite) prMerger(reviews *usecase.DocumentReviews) *usecase.PRMerge {
	return usecase.NewPRMerge(usecase.PRMergeData{GH: s.reviewGit, OwnerID: statusOwnerID, Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs, Reviews: reviews, Now: s.Clock.Now})
}

func (s *DocumentReviewTestSuite) TestStoreOnlyPRApprovalIsRefusedAtMerge() {
	s.startPRPreview()
	s.forgePRApproval("approved")
	click := controllerslack.MergeClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}

	err := s.prMerger(s.reviews).Merge(s.Ctx, click)

	s.Error(err)
	s.Empty(s.reviewGit.merges)
	s.Require().Error(s.approval(s.reviewGit.head))
}

func (s *DocumentReviewTestSuite) TestPRReviewEditedToApprovedInTheStoreIsRefusedAtMerge() {
	s.startPRPreview()
	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	stored := s.localState()
	stored.Decision = "approved"
	s.storeReview(stored)
	click := controllerslack.MergeClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}

	err = s.prMerger(s.reviews).Merge(s.Ctx, click)

	s.Error(err)
	s.Empty(s.reviewGit.merges)
	s.noApprovalEvent(record.ID)
}

func (s *DocumentReviewTestSuite) approveForged(approval string, record domain.DocumentReview, head string) {
	switch approval {
	case "Slack Approve button":
		click := controllerslack.ReviewClick{IssueKey: string(statusRunKey), ReviewID: record.ID, UserID: reviewMember, ChannelID: statusChannelID, MessageTS: s.firstCardTS(record.ID), Approve: true}
		s.refusedClick(click)
	case "owner thread reply":
		ts := s.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
		_, err := s.reviews.ApproveLocalInThread(s.Ctx, statusRunKey, usecase.ThreadApprovalData{Repo: prRepo, SHA: head, MessageTS: ts})
		s.Error(err, "a thread approval of a review the service did not open with this content is refused")
	}
}

func (s *DocumentReviewTestSuite) TestApprovalOfAReviewTheServiceNeverOpenedIsRefused() {
	for _, approval := range []string{"Slack Approve button", "owner thread reply"} {
		s.Run(approval, func() {
			child := s.childSuite()
			defer child.TearDownTest()
			checkout, head, _ := child.localDraft(false)
			forged := child.forgeLocalReview(checkout, head, "open")

			child.approveForged(approval, forged, head)

			child.NotEqual("approved", child.localState().Decision)
			child.noApprovalEvent(forged.ID)
			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head))
		})
	}
}
