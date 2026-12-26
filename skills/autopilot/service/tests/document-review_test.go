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
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/linear"
	"github.com/sadensmol/autopilot/internal/proc"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const reviewedArticle = "content/article.md"
const reviewedContent = "# A draft\n\nThe owner reviews this version.\n"
const reviewMember = "U-MEMBER"
const reviewReplyTS = "1700002100.000100"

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
func (g *documentReviewGit) Merge(_ context.Context, _, _, head string) error {
	if head != g.head { return fmt.Errorf("PR head changed") }
	g.merges = append(g.merges, head)
	return nil
}
func (g *documentReviewGit) ReviewComments(context.Context, gh.PRRef) ([]gh.ReviewComment, error) { return nil, nil }
func (g *documentReviewGit) DeleteBranch(context.Context, gh.PRRef, string) error { return nil }

type DocumentReviewTestSuite struct {
	*statusBase
	fixture *PRTestTestSuite
	reviews *usecase.DocumentReviews
	tester *usecase.PRTest
	reviewDir string
	reviewConfig config.Registry
	reviewGit *documentReviewGit
	reviewBin string
	tunnelStopped chan struct{}
	linkMu sync.Mutex
	links []chan struct{}
}

func TestDocumentReviewTestSuite(t *testing.T) {
	suite.Run(t, &DocumentReviewTestSuite{statusBase: new(statusBase)})
}

func (s *DocumentReviewTestSuite) SetupTest() {
	s.fixture = new(PRTestTestSuite)
	s.fixture.SetT(s.T())
	s.fixture.SetupTest()
	s.statusBase = &s.fixture.statusBase
	cmd := exec.Command("git", "-C", filepath.Join(s.fixture.workspace, prRepo), "remote", "get-url", "origin")
	originBytes, err := cmd.Output()
	s.Require().NoError(err)
	origin := strings.TrimSpace(string(originBytes))
	s.fixture.git(origin, "switch", "-q", "pr")
	s.Require().NoError(os.MkdirAll(filepath.Join(origin, "content"), 0o700))
	s.Require().NoError(os.WriteFile(filepath.Join(origin, reviewedArticle), []byte(reviewedContent), 0o600))
	s.fixture.git(origin, "add", reviewedArticle)
	s.fixture.git(origin, "commit", "-q", "-m", "draft for review")
	s.fixture.git(origin, "update-ref", "refs/pull/7/head", "pr")
	s.fixture.git(origin, "switch", "-q", "main")
	head, err := exec.Command("git", "-C", origin, "rev-parse", "refs/pull/7/head").Output()
	s.Require().NoError(err)
	s.reviewGit = &documentReviewGit{head: strings.TrimSpace(string(head)), files: []string{reviewedArticle}}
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
	d := s.fixture.testerData("acme", s.reviewConfig)
	d.GH, d.Reviews = s.reviewGit, s.reviews
	s.tester = usecase.NewPRTest(d)
	s.fixture.click(s.tester)
	s.tester.Wait()
	s.Require().Equal(usecase.TestReady, s.fixture.settled(s.tester).Phase)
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
	_, err := s.tester.StopCurrent(s.Ctx)
	s.Require().NoError(err)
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

func (s *DocumentReviewTestSuite) TestLocalPolicyClassifiesPinnedArticleAndAssetDiffs() {
	for _, change := range []string{"maintenance edit", "adjacent directory", "maintenance rename", "article addition", "article edit", "article deletion", "rename out", "rename in", "mixed", "referenced root asset", "referenced relative asset", "article-local asset", "unreferenced root asset", "asset deletion", "asset rename out"} {
		s.Run(change, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, _ := child.localScopeBase()
			file, body := "Projects.md", "Updated maintenance.\n"
			protected := true
			switch change {
			case "maintenance edit":
				protected = false
			case "adjacent directory":
				file, protected = "content-other/article.md", false
			case "maintenance rename":
				child.fixture.git(checkout, "mv", "Projects.md", "Projects-renamed.md")
				file, protected = "", false
			case "article addition":
				file = "content/new.md"
			case "article edit":
				file = reviewedArticle
			case "article deletion":
				child.fixture.git(checkout, "rm", reviewedArticle)
				file = ""
			case "rename out":
				child.fixture.git(checkout, "mv", reviewedArticle, "Unprotected.md")
				file = ""
			case "rename in":
				child.fixture.git(checkout, "mv", "Projects.md", "content/new.md")
				file = ""
			case "mixed":
				child.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("Changed protected article.\n"), 0o600))
			case "referenced root asset":
				file = "static/images/frame.jpg"
			case "referenced relative asset":
				file = "shared/frame.jpg"
			case "article-local asset":
				file = "content/new-image.jpg"
			case "unreferenced root asset":
				file = "static/images/unreferenced.jpg"
			case "asset deletion":
				child.fixture.git(checkout, "rm", "static/images/frame.jpg")
				file = ""
			case "asset rename out":
				child.fixture.git(checkout, "mv", "static/images/frame.jpg", "shared/moved.jpg")
				file = ""
			}
			if file != "" {
				child.Require().NoError(os.MkdirAll(filepath.Dir(filepath.Join(checkout, file)), 0o700))
				child.Require().NoError(os.WriteFile(filepath.Join(checkout, file), []byte(body), 0o600))
			}
			head := child.commitLocalScope(checkout)

			response := socket.NewLocalReviewHandler(child.reviews, true)(child.Ctx, socket.Request{Key: string(statusRunKey), Repo: prRepo, SHA: head})

			if protected {
				child.Equal(socket.CodeError, response.Code, response.Output)
				child.Contains(response.Error, "approval")
			} else {
				child.Equal(socket.CodeOK, response.Code, response.Error)
				child.Contains(response.Output, "publication check passed")
			}
		})
	}
}

func (s *DocumentReviewTestSuite) TestLocalPolicyWrongFileAndUnreferencedAssetsCannotReuseApproval() {
	for _, change := range []string{"another article", "unreferenced image", "later article content"} {
		s.Run(change, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, baseline := child.localScopeBase()
			_, err := child.reviews.StartLocal(child.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: baseline})
			child.Require().NoError(err)
			child.decide("approved", "Approved only this article and its images.")
			file := "content/other.md"
			if change == "unreferenced image" {
				file = "static/images/unused.jpg"
			}
			if change == "later article content" {
				file = reviewedArticle
			}
			child.Require().NoError(os.WriteFile(filepath.Join(checkout, file), []byte("Not covered by the approved version.\n"), 0o600))
			head := child.commitLocalScope(checkout)
			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head), "a new commit is not automatically adopted")
			if change != "later article content" {
				_, err = child.reviews.StartLocal(child.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
				child.Require().NoError(err)
				child.Require().ErrorContains(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head), "does not cover")
			} else {
				child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, baseline))
			}
		})
	}
}

func (s *DocumentReviewTestSuite) TestLocalPolicyAssetOnlyChangeRequiresAndAcceptsCurrentOwnerReview() {
	checkout, _ := s.localScopeBase()
	imageFile := filepath.Join(checkout, "shared", "frame.jpg")
	picture, err := os.ReadFile(imageFile)
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(imageFile, append(picture, '\n'), 0o600))
	head := s.commitLocalScope(checkout)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	_, err = s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)
	s.decide("approved", "Approve the changed referenced image in this article.")

	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestLocalPolicyNeverExemptsAnAlreadyApprovedAssetFromProtection() {
	checkout, baseline := s.localScopeBase()
	_, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: baseline})
	s.Require().NoError(err)
	s.decide("approved", "This approval binds the article and both images.")
	s.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("# Existing article\n<img src=\"../shared/frame.jpg\">\n"), 0o600))
	newBase := s.commitLocalScope(checkout)
	s.fixture.git(checkout, "update-ref", "refs/heads/main", newBase)
	s.Require().NoError(os.WriteFile(filepath.Join(checkout, "shared", "frame.jpg"), []byte("Changed previously approved image."), 0o600))
	head := s.commitLocalScope(checkout)

	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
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

func (s *DocumentReviewTestSuite) TestLocalProtectedScopeNeedsApprovalBeforeNativePublicationAndAutoMerge() {
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, _ := child.localScopeBase()
			article, err := os.ReadFile(filepath.Join(checkout, reviewedArticle))
			child.Require().NoError(err)
			child.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte(fmt.Sprintf("%s\nA protected revision.\n", article)), 0o600))
			head := child.commitLocalScope(checkout)
			verdicts := repository.NewVerdict(child.DB)
			child.Require().NoError(verdicts.Save(child.Ctx, domain.Verdict{IssueKey: statusRunKey, Repo: prRepo, SHA: head, Checks: []domain.CheckResult{{Name: "tests-pass", Status: domain.CheckPass}}}, child.Clock.Now()))
			merger := usecase.NewPRMerge(usecase.PRMergeData{GH: child.reviewGit, Runs: child.runs, Slack: slackpost.NewPoster(child.slack.API()), Reviews: child.reviews, Verdicts: verdicts, Now: child.Clock.Now})
			open := usecase.NewPROpen(usecase.PROpenData{Registry: child.reviewConfig, GH: child.reviewGit, Runs: child.runs, Reviews: child.reviews, Verdicts: verdicts, Guard: child.newAsk(), Slack: slackpost.NewPoster(child.slack.API()), Now: child.Clock.Now})
			control := new(CLISuite)
			control.SetT(s.T())
			control.SetupTest()
			defer control.TearDownTest()
			mux := socket.NewMux()
			mux.Register(socket.VerbLocalReviewCheck, socket.NewLocalReviewHandler(child.reviews, true))
			mux.Register(socket.VerbPR, socket.NewPRHandler(open))
			mux.Register(socket.VerbMerge, socket.NewMergeRequestHandler(merger))
			control.start(mux)
			env := map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}
			for _, args := range [][]string{{"local-review-check", string(statusRunKey), "--repo", prRepo, "--sha", head}, {"pr", string(statusRunKey), prURL}} {
				code, _, errOut := control.cliRun(env, checkout, args...)
				child.Require().Equal(1, code)
				child.Contains(errOut, "approval")
			}
			child.Require().NoError(child.runs.SetPR(child.Ctx, statusRunKey, prRepo, prURL, child.Clock.Now()))
			code, _, errOut := control.cliRun(env, control.workspace, "merge", string(statusRunKey), "--repo", prRepo, "--sha", head)
			child.Require().Equal(1, code)
			child.Contains(errOut, "approval")
			registry := child.reviewConfig
			registry.Projects[0].AutoMerge = true
			child.Require().NoError(child.runs.SetPhase(child.Ctx, statusRunKey, "pr", child.Clock.Now()))
			child.Require().NoError(child.runs.SetAutoMergeWanted(child.Ctx, statusRunKey, prRepo, head, child.Clock.Now()))
			watch := usecase.NewPRWatch(usecase.PRWatchData{Registry: registry, GH: child.reviewGit, Runs: child.runs, Slack: slackpost.NewPoster(child.slack.API()), Waker: child.newWaker(), Reviews: child.reviews, Now: child.Clock.Now})
			child.Require().Error(watch.Tick(child.Ctx))
			child.Empty(child.reviewGit.merges)
			_, err = child.reviews.StartLocal(child.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
			child.Require().NoError(err)
			child.decide("approved", "Approve this exact revision.")

			code, _, errOut = control.cliRun(env, checkout, "local-review-check", string(statusRunKey), "--repo", prRepo, "--sha", head)
			child.Require().Equal(0, code, errOut)
			code, _, errOut = control.cliRun(env, checkout, "pr", string(statusRunKey), prURL)
			child.Require().Equal(0, code, errOut)
			code, _, errOut = control.cliRun(env, control.workspace, "merge", string(statusRunKey), "--repo", prRepo, "--sha", head)
			child.Require().Equal(0, code, errOut)
			child.Equal([]string{head}, child.reviewGit.merges)
		})
	}
}

func (s *DocumentReviewTestSuite) TestLocalMaintenanceRegistrationAndMergeShareScopeAndKeepTheTestSlot() {
	for _, mode := range []string{"explicit native merge", "registration auto merge", "pending auto merge"} {
		s.Run(mode, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, _ := child.localScopeBase()
			child.Require().NoError(os.WriteFile(filepath.Join(checkout, "Projects.md"), []byte("Maintenance update.\n"), 0o600))
			head := child.commitLocalScope(checkout)
			slots := testslot.New(child.fixture.slots)
			holder, claimed, err := slots.Claim(domain.TestSlot{Workspace: "acme", IssueKey: statusRunKey, Repo: prRepo, Dir: child.T().TempDir(), SHA: head})
			child.Require().NoError(err)
			child.Require().True(claimed)
			defer func() { child.Require().NoError(slots.Release(holder.Workspace, holder.IssueKey, holder.Repo)) }()
			verdicts := repository.NewVerdict(child.DB)
			merger := usecase.NewPRMerge(usecase.PRMergeData{GH: child.reviewGit, Runs: child.runs, Slack: slackpost.NewPoster(child.slack.API()), Reviews: child.reviews, Verdicts: verdicts, Now: child.Clock.Now})
			registry := child.reviewConfig
			stops := new(testStops)
			if mode != "explicit native merge" {
				registry.Projects[0].AutoMerge = true
				child.Require().NoError(verdicts.Save(child.Ctx, domain.Verdict{IssueKey: statusRunKey, Repo: prRepo, SHA: head, Checks: []domain.CheckResult{{Name: "tests-pass", Status: domain.CheckPass}}}, child.Clock.Now()))
			}
			openData := usecase.PROpenData{Registry: registry, GH: child.reviewGit, Runs: child.runs, Reviews: child.reviews, Verdicts: verdicts, Guard: child.newAsk(), Slack: slackpost.NewPoster(child.slack.API()), Tests: stops, Now: child.Clock.Now}
			if mode == "registration auto merge" {
				openData.Merger = merger
			}
			open := usecase.NewPROpen(openData)
			response := socket.NewPRHandler(open)(child.Ctx, socket.Request{Key: string(statusRunKey), URL: prURL})
			child.Require().Equal(socket.CodeOK, response.Code, response.Error)
			if mode == "explicit native merge" {
				request := socket.Request{Key: string(statusRunKey), Repo: prRepo, SHA: head}
				response = socket.NewMergeRequestHandler(merger)(child.Ctx, request)
				child.Require().Equal(socket.CodeError, response.Code, "review scope must not bypass the native gate requirement")
				child.Require().NoError(verdicts.Save(child.Ctx, domain.Verdict{IssueKey: statusRunKey, Repo: prRepo, SHA: head, Checks: []domain.CheckResult{{Name: "tests-pass", Status: domain.CheckPass}}}, child.Clock.Now()))
				response = socket.NewMergeRequestHandler(merger)(child.Ctx, request)
				child.Require().Equal(socket.CodeOK, response.Code, response.Error)
			}
			if mode == "pending auto merge" {
				child.Require().NoError(child.runs.SetPhase(child.Ctx, statusRunKey, "pr", child.Clock.Now()))
				child.Require().NoError(child.runs.SetAutoMergeWanted(child.Ctx, statusRunKey, prRepo, head, child.Clock.Now()))
				watch := usecase.NewPRWatch(usecase.PRWatchData{Registry: registry, GH: child.reviewGit, Runs: child.runs, Slack: slackpost.NewPoster(child.slack.API()), Waker: child.newWaker(), Reviews: child.reviews, Tests: stops, Now: child.Clock.Now})
				child.Require().NoError(watch.Tick(child.Ctx))
			}

			child.Equal([]string{head}, child.reviewGit.merges)
			current, held, err := slots.Current()
			child.Require().NoError(err)
			child.True(held)
			child.Equal(holder, current)
			child.Empty(stops.repos)
			_, err = child.reviews.State(statusRunKey, prRepo)
			child.Require().ErrorIs(err, domain.ErrNotFound)
		})
	}
}

func (s *DocumentReviewTestSuite) TestAdoptNativeApprovalWithoutReviewRestartOrLostEvidence() {
	checkout, head, _ := s.localDraft(true)
	d := s.nativeApprovalFiles(checkout, head)
	originalBinding, err := os.ReadFile(d.Binding)
	s.Require().NoError(err)
	originalResult, err := os.ReadFile(d.Result)
	s.Require().NoError(err)
	s.reviewBin = "/must-not-start-a-review"
	s.reviews = s.newReviews()
	posts := len(s.slack.Posts())

	record, err := s.reviews.AdoptLocal(s.Ctx, statusRunKey, d)

	s.Require().NoError(err)
	s.Equal("approved", record.Decision)
	s.Equal(head, record.SHA)
	s.Require().NotNil(record.Adoption)
	s.Equal(d.Reason, record.Adoption.Reason)
	s.Equal("Retain the owner's native approval note.", record.Feedback)
	s.Equal(posts, len(s.slack.Posts()))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	again, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)
	s.Equal(record.ID, again.ID)
	s.Equal("approved", again.Decision)
	again, err = s.reviews.AdoptLocal(s.Ctx, statusRunKey, d)
	s.Require().NoError(err)
	s.Equal(record.ID, again.ID)
	afterBinding, err := os.ReadFile(d.Binding)
	s.Require().NoError(err)
	s.Equal(originalBinding, afterBinding)
	afterResult, err := os.ReadFile(d.Result)
	s.Require().NoError(err)
	s.Equal(originalResult, afterResult)
	comments, err := os.ReadFile(filepath.Join(filepath.Dir(d.Binding), "persistent-data", "comments.json"))
	s.Require().NoError(err)
	s.Contains(string(comments), "Keep these native comments")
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

func (s *DocumentReviewTestSuite) TestNativePublicationUsesAdoptedApprovalWithoutAnotherMergeClick() {
	checkout, head, _ := s.localDraft(true)
	d := s.nativeApprovalFiles(checkout, head)
	s.Require().NoError(s.runs.SetPR(s.Ctx, statusRunKey, prRepo, prURL, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRWatch(s.Ctx, statusRunKey, prRepo, domain.PRWatch{State: "open"}, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRCard(s.Ctx, statusRunKey, prRepo, domain.PRCard{}, s.Clock.Now()))
	s.reviewGit.head = head
	verdicts := repository.NewVerdict(s.DB)
	merger := usecase.NewPRMerge(usecase.PRMergeData{GH: s.reviewGit, Runs: s.runs, Slack: slackpost.NewPoster(s.slack.API()), Reviews: s.reviews, Verdicts: verdicts, Now: s.Clock.Now})
	s.Require().Error(merger.Request(s.Ctx, statusRunKey, prRepo, head), "a native publication request cannot skip the service gate")
	s.Require().NoError(verdicts.Save(s.Ctx, domain.Verdict{IssueKey: statusRunKey, Repo: prRepo, SHA: head, Checks: []domain.CheckResult{{Name: "tests-pass", Status: domain.CheckPass}}}, s.Clock.Now()))
	s.Require().Error(merger.Request(s.Ctx, statusRunKey, prRepo, head))
	s.Empty(s.reviewGit.merges)
	_, err := s.reviews.AdoptLocal(s.Ctx, statusRunKey, d)
	s.Require().NoError(err)

	s.Require().NoError(merger.Request(s.Ctx, statusRunKey, prRepo, head))

	s.Equal([]string{head}, s.reviewGit.merges)
	s.Require().Error(merger.Request(s.Ctx, statusRunKey, "other-repo", head))
	s.Require().Error(merger.Request(s.Ctx, statusRunKey, prRepo, "a-newer-unapproved-head"))
	s.Len(s.reviewGit.merges, 1)
}

func (s *DocumentReviewTestSuite) TestLocalReviewNeedsNoPRGitHubRemoteOrTestSlot() {
	_, head, _ := s.localDraft(false)
	posts := len(s.slack.Posts())

	record, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})

	s.Require().NoError(err)
	s.True(record.Local)
	s.Empty(record.PRURL)
	s.Equal(head, record.SHA)
	s.Equal(posts+1, len(s.slack.Posts()))
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	open := usecase.NewPROpen(usecase.PROpenData{Registry: s.reviewConfig, Runs: s.runs, Reviews: s.reviews, Guard: s.newAsk()})
	s.Require().ErrorContains(open.Open(s.Ctx, statusRunKey, prURL), "do not push")
	s.decide("approved", "")
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	s.Contains(s.inboxText(), "Local review feedback on")
	again, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)
	s.Equal(record.ID, again.ID)
	s.Equal(posts+1, len(s.slack.Posts()))
}

func (s *DocumentReviewTestSuite) threadReply(threadTS, author string, at time.Time) string {
	ts := fmt.Sprintf("%d.%06d", at.Unix(), at.Nanosecond()/1000)
	s.slack.AddReply(statusChannelID, threadTS, ts, fmt.Sprintf(`{"type":"message",%s,"text":"Approved, publish it.","ts":%q,"thread_ts":%q}`, author, ts, threadTS))
	return ts
}

func (s *DocumentReviewTestSuite) TestOwnerApprovalInTheRunThreadApprovesTheUnchangedLocalDraft() {
	_, head, _ := s.localDraft(false)
	_, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)
	ts := s.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))

	record, err := s.reviews.ApproveLocalInThread(s.Ctx, statusRunKey, usecase.ThreadApprovalData{Repo: prRepo, SHA: head, MessageTS: ts})

	s.Require().NoError(err)
	s.Equal("approved", record.Decision)
	s.Equal(ts, record.ChatApproval)
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Require().NoError(s.reviews.Stop(s.Ctx, statusRunKey, prRepo))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head), "closing the review page keeps the thread approval")
}

func (s *DocumentReviewTestSuite) TestThreadApprovalRefusesWhatTheOwnerDidNotApprove() {
	tests := []struct {
		name    string
		refusal string
		arrange func(c *DocumentReviewTestSuite, checkout, head string) (string, string)
	}{
		{"bot message", "", func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply(statusThreadTS, `"user":"UBOT","bot_id":"BBOT"`, time.Now().Add(time.Second))
		}},
		{"message outside the run thread", "", func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply("1700009000.000100", `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"message older than the review", "", func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(-time.Hour))
		}},
		{"changed draft", "", func(c *DocumentReviewTestSuite, checkout, _ string) (string, string) {
			c.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("# A changed draft\n"), 0o600))
			c.fixture.git(checkout, "commit", "--quiet", "-am", "unreviewed revision")
			changed, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
			c.Require().NoError(err)
			return strings.TrimSpace(string(changed)), c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"no message ts", "the owner's message ts", func(_ *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, ""
		}},
		{"malformed message ts", "invalid slack message ts", func(_ *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, "yesterday"
		}},
		{"commit other than the checkout head", "must equal the current local HEAD", func(c *DocumentReviewTestSuite, _, _ string) (string, string) {
			return strings.Repeat("a", 40), c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"review snapshot that is gone", "cannot read when the local review opened", func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			state, err := c.reviews.State(statusRunKey, prRepo)
			c.Require().NoError(err)
			c.Require().NoError(os.Remove(state.Documents[0].Snapshot))
			return head, c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"reply that belongs to another thread", "must be a reply in the run thread", func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			at := time.Now().Add(time.Second)
			ts := fmt.Sprintf("%d.%06d", at.Unix(), at.Nanosecond()/1000)
			c.slack.AddReply(statusChannelID, statusThreadTS, ts, fmt.Sprintf(`{"type":"message","user":"UOWNER","text":"Approved, publish it.","ts":%q,"thread_ts":"1700009000.000100"}`, ts))
			return head, ts
		}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, head, _ := child.localDraft(false)
			_, err := child.reviews.StartLocal(child.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
			child.Require().NoError(err)
			sha, ts := tt.arrange(child, checkout, head)

			_, err = child.reviews.ApproveLocalInThread(child.Ctx, statusRunKey, usecase.ThreadApprovalData{Repo: prRepo, SHA: sha, MessageTS: ts})

			child.Require().Error(err)
			if tt.refusal != "" {
				child.Require().ErrorContains(err, tt.refusal)
			}
			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, sha))
		})
	}
}

func (s *DocumentReviewTestSuite) TestThreadApprovalButtonsThatCannotBeClosedAreClosedOnALaterPass() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	card := s.firstCardTS(record.ID)
	ts := s.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
	s.rejectChat("internal_error")

	approved, err := s.reviews.ApproveLocalInThread(s.Ctx, statusRunKey, usecase.ThreadApprovalData{Repo: prRepo, SHA: head, MessageTS: ts})

	s.Require().NoError(err)
	s.Equal("approved", approved.Decision)
	defer s.runService(s.reviews)()
	s.Never(func() bool { return s.localState().ButtonsClosed }, time.Second, 20*time.Millisecond, "Slack still refuses the update")
	s.rejectChat("")
	s.Require().Eventually(func() bool { return s.localState().ButtonsClosed }, 10*time.Second, 20*time.Millisecond)
	s.True(s.closedWith(card, "Approved by <@UOWNER> in this thread"))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestThreadApprovalNeedsAnOpenedLocalReview() {
	_, head, _ := s.localDraft(false)
	ts := s.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))

	_, err := s.reviews.ApproveLocalInThread(s.Ctx, statusRunKey, usecase.ThreadApprovalData{Repo: prRepo, SHA: head, MessageTS: ts})

	s.Require().Error(err)
}

func (s *DocumentReviewTestSuite) TestLocalPolicyMaintenancePRRegistersThroughBothNativeHarnessFlows() {
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, baseline, _ := child.localDraft(false)
			child.fixture.git(checkout, "update-ref", "refs/heads/main", baseline)
			child.reviewGit.base = baseline
			for _, file := range []string{"Projects.md", "Skills.md", "tests/maintenance_test.go"} {
				child.Require().NoError(os.MkdirAll(filepath.Dir(filepath.Join(checkout, file)), 0o700))
				child.Require().NoError(os.WriteFile(filepath.Join(checkout, file), []byte("Maintenance content.\n"), 0o600))
			}
			child.fixture.git(checkout, "add", "Projects.md", "Skills.md", "tests/maintenance_test.go")
			child.fixture.git(checkout, "commit", "--quiet", "-m", "maintenance outside protected article scope")
			head, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
			child.Require().NoError(err)
			child.reviewGit.head = strings.TrimSpace(string(head))
			verdicts := repository.NewVerdict(child.DB)
			child.Require().NoError(verdicts.Save(child.Ctx, domain.Verdict{IssueKey: statusRunKey, Repo: prRepo, SHA: child.reviewGit.head, Checks: []domain.CheckResult{{Name: "tests-pass", Status: domain.CheckPass}}}, child.Clock.Now()))
			open := usecase.NewPROpen(usecase.PROpenData{
				Registry: child.reviewConfig, GH: child.reviewGit, Runs: child.runs, Reviews: child.reviews,
				Verdicts: verdicts, Guard: child.newAsk(), Slack: slackpost.NewPoster(child.slack.API()), Now: child.Clock.Now,
			})
			control := new(CLISuite)
			control.SetT(s.T())
			control.SetupTest()
			defer control.TearDownTest()
			mux := socket.NewMux()
			mux.Register(socket.VerbPR, socket.NewPRHandler(open))
			control.start(mux)

			code, _, errOut := control.cliRun(map[string]string{"AUTOPILOT_SOCKET": control.sockPath, "AUTOPILOT_HARNESS": harness}, checkout, "pr", string(statusRunKey), prURL)

			child.Require().Equal(0, code, errOut)
			repos, err := child.runs.Repos(child.Ctx, statusRunKey)
			child.Require().NoError(err)
			child.Require().Len(repos, 1)
			child.Equal(prURL, repos[0].PRURL)
			child.Equal("open", repos[0].Watch.State)
			_, err = child.reviews.State(statusRunKey, prRepo)
			child.Require().ErrorIs(err, domain.ErrNotFound, "maintenance must not fabricate an article approval")
		})
	}
}

func (s *DocumentReviewTestSuite) TestLocalPolicyPreventsLegacyReviewFromUpdatingGitHub() {
	_, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("annotated", "Revise locally before any publication.")
	s.reviewConfig.Projects[0].Repos[0].Review.Mode = "local"
	local := s.newReviews()

	s.Require().NoError(local.Deliver(s.Ctx))

	s.Contains(s.inboxText(), "Local review feedback on")
	state, err := local.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.True(state.Delivered)
	s.True(state.StatusReported)
}

func (s *DocumentReviewTestSuite) TestLocalPolicyCommitAndFrozenPRCheckpointDoNotBlockReviewDelivery() {
	checkout, oldHead, _ := s.localDraft(true)
	const oldRequirement = "Owner reviews the GitHub PR before publication"
	s.Require().NoError(s.runs.SetRedBase(s.Ctx, statusRunKey, domain.RedBase{
		Repo: prRepo, BaseSHA: oldHead, TestsSHA: oldHead,
		CriteriaTests: []domain.CriterionTest{{CriterionID: "AC1", Requirement: "manual", Manual: oldRequirement,
			ManualCases: map[string][]string{"happy": {"Open the PR"}, "negative": {"Reject publication without PR review"}}, HasInputs: true}},
	}, s.Clock.Now()))
	s.Require().NoError(os.WriteFile(filepath.Join(checkout, "AGENTS.md"), []byte("Review local commits before any upload.\n"), 0o600))
	s.fixture.git(checkout, "add", "AGENTS.md")
	s.fixture.git(checkout, "commit", "--quiet", "-m", "local review policy")
	head, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
	s.Require().NoError(err)
	current := strings.TrimSpace(string(head))
	s.NotEqual(oldHead, current)
	posts := len(s.slack.Posts())

	record, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: current})

	s.Require().NoError(err)
	s.Equal(current, record.SHA)
	s.Equal(posts+1, len(s.slack.Posts()))
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal(oldHead, repos[0].RedTestsSHA)
	s.Equal(oldRequirement, repos[0].RedCriteriaTests[0].Manual)
}

func (s *DocumentReviewTestSuite) TestLocalReviewEndedByAServiceRestartStartsAgainForTheSameDraft() {
	_, head, _ := s.localDraft(false)
	ctx, cancel := context.WithCancel(s.Ctx)
	running := make(chan struct{})
	go func() { defer close(running); s.reviews.Run(ctx) }()
	first, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)
	posts := len(s.slack.Posts())

	cancel()
	<-running
	ended, err := s.reviews.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal("open", ended.Decision, "a restart is not the owner's dismissal")
	again, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)
	s.Equal(first.ID, again.ID, "the open review of the same draft stays the review")
	s.Equal(posts, len(s.slack.Posts()), "the review waits for the service start to post its new link")

	restarted, stop := context.WithCancel(s.Ctx)
	defer func() { stop(); <-running }()
	running = make(chan struct{})
	go func() { defer close(running); s.reviews.Run(restarted) }()

	s.Require().Eventually(func() bool { return len(s.slack.Posts()) == posts+1 }, 5*time.Second, 10*time.Millisecond, "the service start posts the new link of the same review")
	state, err := s.reviews.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal(first.ID, state.ID)
	s.Equal("open", state.Decision)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head), "a restarted review never approves")
}

func (s *DocumentReviewTestSuite) TestLocalStopPreservesUnsentCommentsWithoutATestSlot() {
	_, head, _ := s.localDraft(false)
	record, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)

	response := socket.NewLocalReviewStopHandler(s.reviews)(s.Ctx, socket.Request{Key: string(statusRunKey), Repo: prRepo})

	s.Equal(socket.CodeOK, response.Code, response.Error)
	draft, err := os.ReadFile(filepath.Join(record.Dir, "draft.json"))
	s.Require().NoError(err)
	s.Contains(string(draft), "unsent owner comment")
	state, err := s.reviews.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal(record.ID, state.ID)
	s.Equal("dismissed", state.Decision)
}

func (s *DocumentReviewTestSuite) TestLocalReviewBindsFullFrameImagesAndRejectsDirtyOrNewRevisions() {
	checkout, head, picture := s.localDraft(true)
	record, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
	s.Require().NoError(err)
	s.Require().Len(record.Assets, 1)
	snapshot, err := os.ReadFile(record.Assets[0].Snapshot)
	s.Require().NoError(err)
	s.Equal(picture, snapshot)
	s.decide("approved", "")
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("Changed local draft."), 0o600))
	s.Require().ErrorContains(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head), "clean")
	s.fixture.git(checkout, "add", reviewedArticle)
	s.fixture.git(checkout, "commit", "--quiet", "-m", "local revision")
	newHead, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
	s.Require().NoError(err)
	sha := strings.TrimSpace(string(newHead))
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, sha))
	next, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: sha})
	s.Require().NoError(err)
	s.NotEqual(record.ID, next.ID)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, sha))
}

func (s *DocumentReviewTestSuite) TestRealLocalReviewServesCommittedImagesWithoutGitHub() {
	if os.Getenv("AUTOPILOT_TEST_REAL_PLANNOTATOR") != "1" { s.T().Skip("optional installed CLI smoke test") }
	bin, err := exec.LookPath("plannotator")
	s.Require().NoError(err)
	_, head, picture := s.localDraft(true)
	s.reviewBin = bin
	s.reviews = s.newReviews()

	record, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})

	s.Require().NoError(err)
	s.Require().Len(record.Assets, 1)
	actual, err := os.ReadFile(record.Assets[0].Snapshot)
	s.Require().NoError(err)
	s.Equal(picture, actual)
	port := s.reviewConfig.Projects[0].Repos[0].Review.Port
	request, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/image?path=%s", port, url.QueryEscape(record.Assets[0].Snapshot)), nil)
	s.Require().NoError(err)
	request.Host = "review.example"
	response, err := http.DefaultClient.Do(request)
	s.Require().NoError(err)
	s.Equal(http.StatusOK, response.StatusCode)
	imageBody, err := io.ReadAll(response.Body)
	s.Require().NoError(err)
	s.Require().NoError(response.Body.Close())
	s.Equal(picture, imageBody)
	s.decide("dismissed", "")
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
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

func (s *DocumentReviewTestSuite) TestAnnotationsAreDurableAndReturnToSameRunAfterServiceRecreation() {
	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("annotated", "Add the missing source and simplify the introduction.")
	s.Require().Error(s.approval(s.reviewGit.head))

	recreated := s.newReviews()
	s.Require().NoError(recreated.Deliver(s.Ctx))

	s.Contains(s.inboxText(), fmt.Sprintf("PR feedback on %s", prURL))
	s.Contains(s.inboxText(), record.SHA)
	stored, err := recreated.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal("Add the missing source and simplify the introduction.", stored.Feedback)
	s.True(stored.Delivered)
	before := s.inboxText()
	s.Require().NoError(recreated.Deliver(s.Ctx))
	s.Equal(before, s.inboxText())
}

func (s *DocumentReviewTestSuite) TestUnchangedOpenReviewKeepsOneHeadlessServerAndOneSlackLink() {
	s.T().Setenv("PLANNOTATOR_BROWSER", "must-not-open-a-browser")
	s.T().Setenv("AGTERM_ENABLED", "1")
	posts := len(s.slack.Posts())
	first, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	launch, err := os.ReadFile(filepath.Join(first.Dir, "launch.json"))
	s.Require().NoError(err)
	var environment map[string]string
	s.Require().NoError(json.Unmarshal(launch, &environment))
	s.Equal("none", environment["browser"])
	s.Equal("disabled", environment["share"])
	s.Equal("1", environment["agterm"])

	again, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)

	s.Require().NoError(err)
	s.Equal(first.ID, again.ID)
	s.Equal(first.URL, again.URL)
	s.Equal(posts+1, len(s.slack.Posts()))
}

func (s *DocumentReviewTestSuite) TestRegisteredPRWithNoSlackCardStillPostsOneVerifiedReviewLink() {
	s.Require().NoError(s.runs.SetPRCard(s.Ctx, statusRunKey, prRepo, domain.PRCard{}, s.Clock.Now()))
	s.Require().NoError(s.runs.SetPRWatch(s.Ctx, statusRunKey, prRepo, domain.PRWatch{State: "open"}, s.Clock.Now()))
	posts := len(s.slack.Posts())

	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)

	s.Require().NoError(err)
	s.Equal("open", record.Decision)
	s.Equal(s.reviewGit.head, record.SHA)
	s.Equal(posts+1, len(s.slack.Posts()))
	post := s.slack.Posts()[posts]
	s.Equal(statusChannelID, post.Channel)
	s.Equal(statusThreadTS, post.ThreadTS)
	s.Contains(post.Text, record.URL)
	repos, err := s.runs.Repos(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal(prURL, repos[0].PRURL)
	s.Equal("open", repos[0].Watch.State)
	s.Empty(repos[0].PRCard.TS)
	s.False(repos[0].MergeWanted)
	s.Require().Error(s.approval(s.reviewGit.head), "a review link is not owner approval")
	again, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal(record.ID, again.ID)
	s.Equal(posts+1, len(s.slack.Posts()))
}

func (s *DocumentReviewTestSuite) TestUnchangedClosedReviewDoesNotRelaunchOrLoseUnsentComments() {
	posts := len(s.slack.Posts())
	first, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Require().NoError(s.reviews.Stop(s.Ctx, statusRunKey, prRepo))
	draft, err := os.ReadFile(filepath.Join(first.Dir, "draft.json"))
	s.Require().NoError(err)
	s.Contains(string(draft), "unsent owner comment")

	again, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)

	s.Require().NoError(err)
	s.Equal(first.ID, again.ID)
	s.Equal("dismissed", again.Decision)
	s.Equal(posts+1, len(s.slack.Posts()))
	retained, err := os.ReadFile(filepath.Join(first.Dir, "draft.json"))
	s.Require().NoError(err)
	s.Equal(draft, retained)
}

func (s *DocumentReviewTestSuite) TestUnchangedDraftOnANewHeadKeepsItsReviewAndVerifiedApproval() {
	first, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("approved", "")
	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	_, err = s.tester.StopCurrent(s.Ctx)
	s.Require().NoError(err)
	originBytes, err := exec.Command("git", "-C", filepath.Join(s.fixture.workspace, prRepo), "remote", "get-url", "origin").Output()
	s.Require().NoError(err)
	origin := strings.TrimSpace(string(originBytes))
	s.fixture.git(origin, "switch", "-q", "pr")
	s.Require().NoError(os.WriteFile(filepath.Join(origin, "unrelated.txt"), []byte("A non-article change.\n"), 0o600))
	s.fixture.git(origin, "add", "unrelated.txt")
	s.fixture.git(origin, "commit", "-q", "-m", "unrelated change")
	s.fixture.git(origin, "update-ref", "refs/pull/7/head", "pr")
	s.fixture.git(origin, "switch", "-q", "main")
	head, err := exec.Command("git", "-C", origin, "rev-parse", "refs/pull/7/head").Output()
	s.Require().NoError(err)
	s.reviewGit.head = strings.TrimSpace(string(head))
	s.Require().Error(s.approval(s.reviewGit.head), "a new head needs an actual document comparison first")
	s.fixture.click(s.tester)
	s.tester.Wait()
	posts := len(s.slack.Posts())
	before := s.inboxText()

	again, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)

	s.Require().NoError(err)
	s.Equal(first.ID, again.ID)
	s.Equal(first.SHA, again.SHA)
	s.Contains(again.EquivalentHeads, s.reviewGit.head)
	s.Equal(posts, len(s.slack.Posts()))
	s.Require().NoError(s.approval(s.reviewGit.head))
	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	s.Equal(fmt.Sprintf("%s:success", s.reviewGit.head), s.reviewGit.statuses[len(s.reviewGit.statuses)-1])
	s.Equal(before, s.inboxText())
	s.Require().Error(s.approval("an-unverified-newer-head"))
}

func (s *DocumentReviewTestSuite) TestFeedbackRevisionNeedsANewReviewBeforeApproval() {
	first, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("annotated", "Add the missing source.")
	_, err = s.tester.StopCurrent(s.Ctx)
	s.Require().NoError(err)
	originBytes, err := exec.Command("git", "-C", filepath.Join(s.fixture.workspace, prRepo), "remote", "get-url", "origin").Output()
	s.Require().NoError(err)
	origin := strings.TrimSpace(string(originBytes))
	s.fixture.git(origin, "switch", "-q", "pr")
	const revised = "# A revised draft\n\nThe missing source is now present.\n"
	s.Require().NoError(os.WriteFile(filepath.Join(origin, reviewedArticle), []byte(revised), 0o600))
	s.fixture.git(origin, "add", reviewedArticle)
	s.fixture.git(origin, "commit", "-q", "-m", "apply owner review")
	s.fixture.git(origin, "update-ref", "refs/pull/7/head", "pr")
	s.fixture.git(origin, "switch", "-q", "main")
	head, err := exec.Command("git", "-C", origin, "rev-parse", "refs/pull/7/head").Output()
	s.Require().NoError(err)
	s.reviewGit.head = strings.TrimSpace(string(head))
	s.Require().Error(s.approval(s.reviewGit.head))
	s.fixture.click(s.tester)
	s.tester.Wait()
	s.Require().Equal(usecase.TestReady, s.fixture.settled(s.tester).Phase)
	s.tunnelStopped = make(chan struct{})
	second, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.NotEqual(first.ID, second.ID)
	s.NotEqual(first.SHA, second.SHA)
	body, err := os.ReadFile(second.Documents[0].Snapshot)
	s.Require().NoError(err)
	s.Equal(revised, string(body))

	s.decide("approved", "")

	s.Require().NoError(s.approval(s.reviewGit.head))
	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	s.Equal(fmt.Sprintf("%s:success", second.SHA), s.reviewGit.statuses[len(s.reviewGit.statuses)-1])
	archive, err := os.ReadFile(filepath.Join(first.Dir, "review.json"))
	s.Require().NoError(err)
	s.Contains(string(archive), "Add the missing source.")
	s.Contains(s.inboxText(), string(statusRunKey))
}

func (s *DocumentReviewTestSuite) TestDismissalAndEditedSnapshotNeverApprove() {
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

func (s *DocumentReviewTestSuite) TestEditedSnapshotNeverApprovesTheProductDraft() {
	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Require().NoError(os.Chmod(record.Documents[0].Snapshot, 0o600))
	s.Require().NoError(os.WriteFile(record.Documents[0].Snapshot, []byte("Edited only in the reviewer copy."), 0o600))

	s.decide("approved", "")

	s.Require().Error(s.approval(s.reviewGit.head))
	state, err := s.reviews.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.Equal("annotated", state.Decision)
	body, err := os.ReadFile(filepath.Join(s.fixture.checkout(), reviewedArticle))
	s.Require().NoError(err)
	s.Equal(reviewedContent, string(body))
}

func (s *DocumentReviewTestSuite) TestTestStopPreservesUnsentCommentsAndStopsReviewTunnel() {
	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)

	stopped, err := s.tester.StopCurrent(s.Ctx)

	s.Require().NoError(err)
	s.True(stopped)
	s.Require().Error(s.approval(s.reviewGit.head))
	draft, err := os.ReadFile(filepath.Join(record.Dir, "draft.json"))
	s.Require().NoError(err)
	s.Contains(string(draft), "unsent owner comment")
	select {
	case <-s.tunnelStopped:
	case <-time.After(time.Second): s.Fail("the review tunnel was not stopped")
	}
	s.Contains(s.inboxText(), "dismissed")
}

func (s *DocumentReviewTestSuite) TestStalePreviewAndMissingSlotCannotOpenReview() {
	s.reviewGit.head = "a-newer-pr-head"
	_, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().ErrorContains(err, "current open PR head")
	s.reviewGit.head = ""
	s.Require().NoError(testslot.New(s.fixture.slots).Release("acme", statusRunKey, prRepo))
	_, err = s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().ErrorContains(err, "preview")
}

func (s *DocumentReviewTestSuite) TestMergeCannotBypassApprovalOrMergeANewerHead() {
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

func (s *DocumentReviewTestSuite) TestPendingMergeWishCannotBypassApproval() {
	s.Require().NoError(s.runs.SetPhase(s.Ctx, statusRunKey, "pr", s.Clock.Now()))
	s.Require().NoError(s.runs.SetMergeWanted(s.Ctx, statusRunKey, prRepo, true, s.Clock.Now()))
	watch := usecase.NewPRWatch(usecase.PRWatchData{
		Registry: s.reviewConfig, GH: s.reviewGit, Runs: s.runs, Slack: slackpost.NewPoster(s.slack.API()),
		Waker: s.newWaker(), Reviews: s.reviews, Now: s.Clock.Now,
	})
	s.Require().Error(watch.Tick(s.Ctx))
	s.Empty(s.reviewGit.merges)
	_, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("approved", "")

	s.Require().NoError(watch.Tick(s.Ctx))

	s.Equal([]string{s.reviewGit.head}, s.reviewGit.merges)
}

func (s *DocumentReviewTestSuite) TestMergeRequestCannotAdvanceItsPinnedHeadEvenAfterApproval() {
	_, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("approved", "")
	merger := usecase.NewPRMerge(usecase.PRMergeData{
		GH: s.reviewGit, Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs, Reviews: s.reviews, Now: s.Clock.Now,
	})
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)

	err = merger.MergeRepo(s.Ctx, run, domain.RunRepo{Repo: prRepo, PRURL: prURL, MergeWantedSHA: "an-older-requested-head"})

	s.Require().ErrorContains(err, "head changed")
	s.Empty(s.reviewGit.merges)
}

func (s *DocumentReviewTestSuite) TestAutoMergeRegistrationDefersToDocumentReview() {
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

func (s *DocumentReviewTestSuite) TestNonDocumentPRGetsASuccessStatusWithoutHumanReview() {
	s.reviewGit.files = []string{"assets/icon.png"}
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)

	pending, err := s.reviews.Prepare(s.Ctx, run, domain.RunRepo{Repo: prRepo, PRURL: prURL}, s.reviewGit.head)

	s.Require().NoError(err)
	s.False(pending)
	s.Equal([]string{fmt.Sprintf("%s:success", s.reviewGit.head)}, s.reviewGit.statuses)
}

func (s *DocumentReviewTestSuite) TestFeedbackDeliverySurvivesAStatusWriteFailure() {
	_, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("annotated", "Keep this feedback during the GitHub outage.")
	s.reviewGit.statusFails = true

	s.Require().Error(s.reviews.Deliver(s.Ctx))

	s.Contains(s.inboxText(), "PR feedback on")
	state, err := s.reviews.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.True(state.Delivered)
	s.False(state.StatusReported)
	before := s.inboxText()
	s.reviewGit.statusFails = false
	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	s.Equal(before, s.inboxText())
	state, err = s.reviews.State(statusRunKey, prRepo)
	s.Require().NoError(err)
	s.True(state.StatusReported)
}

func (s *DocumentReviewTestSuite) TestFeedbackReturnsToClaudeCodeAndOpenCodeRunInboxes() {
	for _, harness := range []string{"claude", "opencode"} {
		s.Run(harness, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			tree := fmt.Sprintf(`{"ok":true,"result":{"windows":[{"workspaces":[{"name":"acme","sessions":[{"id":"sess-1","realized":true,"status":"completed","foreground":[%q]}]}]}]}}`, harness)
			child.Require().NoError(os.WriteFile(filepath.Join(os.Getenv("FAKE_AGTERM_DIR"), "tree.json"), []byte(tree), 0o600))
			record, err := child.reviews.Start(child.Ctx, statusRunKey, prRepo)
			child.Require().NoError(err)
			child.decide("annotated", fmt.Sprintf("Owner feedback for the %s run.", harness))

			child.Require().NoError(child.reviews.Deliver(child.Ctx))

			child.Contains(child.inboxText(), filepath.Join(record.Dir, "review.json"), harness)
			state, err := child.reviews.State(statusRunKey, prRepo)
			child.Require().NoError(err)
			child.Equal(fmt.Sprintf("Owner feedback for the %s run.", harness), state.Feedback)
			child.True(state.Delivered)
		})
	}
}

func (s *DocumentReviewTestSuite) TestRealPlannotatorLocalGateCanDismissWithoutApproval() {
	if os.Getenv("AUTOPILOT_TEST_REAL_PLANNOTATOR") != "1" { s.T().Skip("optional installed CLI smoke test") }
	bin, err := exec.LookPath("plannotator")
	s.Require().NoError(err)
	traps := s.T().TempDir()
	marker := filepath.Join(traps, "unexpected-ui-launch")
	for _, command := range []string{"open", "xdg-open", "agtermctl", "sensible-browser", "gio", "osascript"} {
		s.Require().NoError(os.WriteFile(filepath.Join(traps, command), []byte(fmt.Sprintf("#!/bin/sh\nprintf 'unexpected UI launch\\n' >> %q\nexit 1\n", marker)), 0o700))
	}
	s.T().Setenv("PATH", fmt.Sprintf("%s%c%s", traps, os.PathListSeparator, os.Getenv("PATH")))
	s.T().Setenv("PLANNOTATOR_BROWSER", filepath.Join(traps, "open"))
	s.T().Setenv("AGTERM_ENABLED", "1")
	s.T().Setenv("AGTERM_SESSION_ID", "must-not-open")
	s.T().Setenv("AGTERM_SOCKET", filepath.Join(traps, "not-a-real-socket"))
	s.reviewBin = bin
	s.reviews = s.newReviews()
	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.NoFileExists(marker)
	version, err := os.ReadFile(filepath.Join(record.Dir, "version.txt"))
	s.Require().NoError(err)
	s.Contains(string(version), "plannotator 0.")

	port := s.reviewConfig.Projects[0].Repos[0].Review.Port
	request, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/plan", port), nil)
	s.Require().NoError(err)
	request.Host = "review.example"
	response, err := http.DefaultClient.Do(request)
	s.Require().NoError(err)
	s.Equal(http.StatusOK, response.StatusCode)
	var plan map[string]any
	s.Require().NoError(json.NewDecoder(response.Body).Decode(&plan))
	s.Require().NoError(response.Body.Close())
	s.Equal(false, plan["sharingEnabled"])
	request, err = http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/approve", port), strings.NewReader(`{"serverSession":"stale-review-session"}`))
	s.Require().NoError(err)
	request.Host = "review.example"
	request.Header.Set("Origin", "https://review.example")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response, err = http.DefaultClient.Do(request)
	s.Require().NoError(err)
	s.Require().NoError(response.Body.Close())
	s.Equal(http.StatusConflict, response.StatusCode)
	s.Require().Error(s.approval(s.reviewGit.head))
	request, err = http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/exit?serverSession=%s", port, plan["serverSession"]), nil)
	s.Require().NoError(err)
	request.Host = "review.example"
	request.Header.Set("Origin", "https://review.example")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("X-Forwarded-Proto", "https")
	response, err = http.DefaultClient.Do(request)
	s.Require().NoError(err)
	s.Require().NoError(response.Body.Close())
	s.Equal(http.StatusOK, response.StatusCode)
	s.Require().Eventually(func() bool {
		current, err := s.reviews.State(statusRunKey, prRepo)
		return err == nil && current.Decision == "dismissed"
	}, 5*time.Second, 10*time.Millisecond)

	s.Require().Error(s.approval(s.reviewGit.head))
	s.NoFileExists(marker)
}

func (s *DocumentReviewTestSuite) newLinkedReviews() *usecase.DocumentReviews {
	d := s.reviewsData()
	d.OpenLink = func(context.Context, string) (usecase.ReviewLink, error) {
		s.linkMu.Lock()
		defer s.linkMu.Unlock()
		closed := make(chan struct{})
		s.links = append(s.links, closed)
		return usecase.ReviewLink{URL: fmt.Sprintf("https://review-%d.example", len(s.links)), Closed: closed}, nil
	}
	return usecase.NewDocumentReviews(d)
}

func (s *DocumentReviewTestSuite) breakLink(n int) {
	s.linkMu.Lock()
	defer s.linkMu.Unlock()
	s.Require().Greater(len(s.links), n, "no review link was opened through OpenLink")
	close(s.links[n])
}

func (s *DocumentReviewTestSuite) runService(reviews *usecase.DocumentReviews) func() {
	ctx, cancel := context.WithCancel(s.Ctx)
	done := make(chan struct{})
	go func() { reviews.Run(ctx); close(done) }()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second): s.Fail("the review service did not stop")
		}
	}
}

func (s *DocumentReviewTestSuite) reviewAsk() *usecase.Ask {
	return usecase.NewAsk(usecase.AskData{
		OwnerID: statusOwnerID, Sessions: agterm.New(s.fakeAgterm(), "/tmp/ap-test.sock"), Waker: s.newWaker(), Registry: testRegistry(),
		Linear: linear.NewClient(s.linear.URL(), "k", nil), Slack: slackpost.NewPoster(s.slack.API()), Runs: s.runs, Asks: s.asks,
		Reviews: s.reviews, Now: s.Clock.Now,
	})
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

func (s *DocumentReviewTestSuite) commitArticle(checkout, body string) string {
	s.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte(body), 0o600))
	s.fixture.git(checkout, "add", reviewedArticle)
	s.fixture.git(checkout, "commit", "--quiet", "-m", "revise the reviewed article")
	head, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
	s.Require().NoError(err)
	return strings.TrimSpace(string(head))
}

func (s *DocumentReviewTestSuite) pageServes() bool {
	port := s.reviewConfig.Projects[0].Repos[0].Review.Port
	response, err := (&http.Client{Timeout: time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/api/plan", port))
	if err != nil { return false }
	s.Require().NoError(response.Body.Close())
	return response.StatusCode == http.StatusOK
}

func (s *DocumentReviewTestSuite) closeTab() {
	port := s.reviewConfig.Projects[0].Repos[0].Review.Port
	response, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/api/tab-close", port), "application/json", strings.NewReader("{}"))
	s.Require().NoError(err)
	s.Require().NoError(response.Body.Close())
	s.Require().Equal(http.StatusOK, response.StatusCode)
}

func launchesOf(record domain.DocumentReview) []string {
	body, err := os.ReadFile(filepath.Join(record.Dir, "launches.log"))
	if err != nil { return nil }
	return strings.Split(strings.TrimRight(string(body), "\n"), "\n")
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

func (s *DocumentReviewTestSuite) TestLocalReviewLinkIsOneThreadMessageWithApproveAndRequestChangesButtons() {
	_, head, _ := s.localDraft(false)
	posts := len(s.slack.Posts())

	record := s.startLocalReview(head)

	s.Require().Len(s.slack.Posts(), posts+1)
	post := s.slack.Posts()[posts]
	s.Equal(statusChannelID, post.Channel)
	s.Equal(statusThreadTS, post.ThreadTS)
	shown := fmt.Sprintf("%s\n%s", post.Text, blockTexts(post.Blocks))
	s.Contains(shown, record.URL)
	s.Contains(shown, head[:7])
	value := fmt.Sprintf("%s %s", statusRunKey, record.ID)
	s.ElementsMatch([]string{fmt.Sprintf("%s %s", slackpost.LocalReviewApproveAction, value), fmt.Sprintf("%s %s", slackpost.LocalReviewChangesAction, value)}, reviewButtons(post.Blocks))
	s.Equal([]string{post.TS}, s.localState().Messages)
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

func (s *DocumentReviewTestSuite) TestRepeatedClicksAfterApprovalKeepOneApprovalAndOneFeedbackLine() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	s.Require().NoError(s.reviews.Decide(s.Ctx, s.reviewClick(record, true)))
	s.Require().Eventually(func() bool { return strings.Count(s.inboxText(), "Local review feedback on") == 1 }, 5*time.Second, 20*time.Millisecond)

	s.refusedClick(s.reviewClick(record, true))
	s.refusedClick(s.reviewClick(record, false))

	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	state := s.localState()
	s.Equal("approved", state.Decision)
	s.Equal(reviewMember, state.DecidedBy)
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Equal(1, strings.Count(s.inboxText(), "Local review feedback on"))
}

func (s *DocumentReviewTestSuite) TestOutdatedReviewClickIsRefusedAndTheNewestReviewStaysApprovable() {
	checkout, first, _ := s.localDraft(false)
	old := s.startLocalReview(first)
	oldClick := s.reviewClick(old, true)
	s.Require().NoError(s.reviews.Stop(s.Ctx, statusRunKey, prRepo))
	head := s.commitArticle(checkout, "# A revised draft\n\nThe newest version.\n")
	current := s.startLocalReview(head)
	s.Require().NotEqual(old.ID, current.ID)

	s.refusedClick(oldClick)

	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Equal("open", s.localState().Decision)
	s.Eventually(func() bool { return s.closedWith(oldClick.MessageTS, "outdated") }, 5*time.Second, 20*time.Millisecond)
	s.Require().NoError(s.reviews.Decide(s.Ctx, s.reviewClick(current, true)))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestClickOnAChangedOrDecidedReviewRecordsNothingAndSaysWhy() {
	for _, change := range []string{"committed draft change", "edited snapshot", "decided on the page"} {
		s.Run(change, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			checkout, head, _ := child.localDraft(false)
			record := child.startLocalReview(head)
			click := child.reviewClick(record, true)
			reason := "changed"
			switch change {
			case "committed draft change":
				head = child.commitArticle(checkout, "# A later draft\n\nNot the reviewed version.\n")
			case "edited snapshot":
				child.Require().NoError(os.Chmod(record.Documents[0].Snapshot, 0o600))
				child.Require().NoError(os.WriteFile(record.Documents[0].Snapshot, []byte("Edited only in the reviewer copy."), 0o600))
			case "decided on the page":
				child.decide("annotated", "Rewrite the introduction.")
				reason = ""
			}

			child.refusedClick(click)

			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head))
			child.NotEqual("approved", child.localState().Decision)
			child.Empty(child.localState().DecidedBy)
			child.Eventually(func() bool { return child.closedWith(click.MessageTS, reason) }, 5*time.Second, 20*time.Millisecond)
		})
	}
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

func (s *DocumentReviewTestSuite) TestRequestChangesClickKeepsPageCommentsAsksInTheThreadAndReturnsFeedback() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	click := s.reviewClick(record, false)
	posts := len(s.slack.Posts())

	s.Require().NoError(s.reviews.Decide(s.Ctx, click))

	state := s.localState()
	s.Equal("annotated", state.Decision)
	s.Equal(reviewMember, state.DecidedBy)
	s.Equal("slack", state.DecidedIn)
	draft, err := os.ReadFile(filepath.Join(record.Dir, "draft.json"))
	s.Require().NoError(err)
	s.Contains(string(draft), "unsent owner comment")
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Eventually(func() bool { return s.closedWith(click.MessageTS) }, 5*time.Second, 20*time.Millisecond)
	s.Eventually(func() bool {
		for _, post := range s.slack.Posts()[posts:] {
			if post.ThreadTS == statusThreadTS && strings.Contains(strings.ToLower(post.Text), "what to change") { return true }
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	s.Eventually(func() bool {
		inbox := s.inboxText()
		return strings.Contains(inbox, fmt.Sprintf("Local review feedback on %s", statusRunKey)) && strings.Contains(inbox, "annotated")
	}, 5*time.Second, 20*time.Millisecond)
}

func (s *DocumentReviewTestSuite) TestRequestChangesClickAfterThePageWasClosedStillRecordsChangesRequested() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	click := s.reviewClick(record, false)
	s.decide("dismissed", "")

	s.Require().NoError(s.reviews.Decide(s.Ctx, click))

	state := s.localState()
	s.Equal(record.ID, state.ID)
	s.Equal("annotated", state.Decision)
	s.Equal(reviewMember, state.DecidedBy)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestApproveClickAfterRequestChangesRecordsNoApproval() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	s.Require().NoError(s.reviews.Decide(s.Ctx, s.reviewClick(record, false)))
	s.Require().Equal("annotated", s.localState().Decision)

	s.refusedClick(s.reviewClick(record, true))

	s.Equal("annotated", s.localState().Decision)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestThreadReplyWhileALocalReviewWaitsGetsOneButtonAnswerAndNoApproval() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	posts := len(s.slack.Posts())
	ask := s.reviewAsk()
	reply := controllerslack.Message{ChannelID: statusChannelID, UserID: statusOwnerID, Text: "looks good, merge and deploy", TS: reviewReplyTS, ThreadTS: statusThreadTS}

	s.Require().NoError(ask.ThreadReply(s.Ctx, reply))
	s.Require().NoError(ask.ThreadReply(s.Ctx, reply))

	answers := s.reviewCards(posts, record.ID)
	s.Require().Len(answers, 1)
	s.Equal(statusThreadTS, answers[0].ThreadTS)
	s.Contains(fmt.Sprintf("%s\n%s", answers[0].Text, blockTexts(answers[0].Blocks)), "Approve this version?")
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	state := s.localState()
	s.Equal("open", state.Decision)
	s.Empty(state.DecidedBy)
	s.Equal([]string{reviewReplyTS}, state.PromptedReplies)
	s.Contains(state.Messages, answers[0].TS)
	s.Contains(s.inboxText(), "looks good, merge and deploy")
	s.Contains(s.inboxText(), "never approves")
}

func (s *DocumentReviewTestSuite) TestEachNewThreadReplyGetsItsOwnButtonAnswerOnlyOnce() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	posts := len(s.slack.Posts())
	const laterReply = "1700002200.000100"

	first, err := s.reviews.Prompt(s.Ctx, run, reviewReplyTS)
	s.Require().NoError(err)
	again, err := s.reviews.Prompt(s.Ctx, run, reviewReplyTS)
	s.Require().NoError(err)
	later, err := s.reviews.Prompt(s.Ctx, run, laterReply)
	s.Require().NoError(err)

	s.True(first)
	s.False(again)
	s.True(later)
	s.Len(s.reviewCards(posts, record.ID), 2)
	s.Equal([]string{reviewReplyTS, laterReply}, s.localState().PromptedReplies)
}

func (s *DocumentReviewTestSuite) TestNoButtonAnswerWithoutAWaitingLocalReview() {
	_, head, _ := s.localDraft(false)
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	posts := len(s.slack.Posts())
	before, err := s.reviews.Prompt(s.Ctx, run, "1700002050.000100")
	s.Require().NoError(err)
	s.False(before)
	s.Equal(posts, len(s.slack.Posts()))
	record := s.startLocalReview(head)
	waiting, err := s.reviews.Prompt(s.Ctx, run, reviewReplyTS)
	s.Require().NoError(err)
	s.Require().True(waiting)
	s.decide("approved", "")
	posts = len(s.slack.Posts())

	decided, err := s.reviews.Prompt(s.Ctx, run, "1700002300.000100")

	s.Require().NoError(err)
	s.False(decided)
	s.Empty(s.reviewCards(posts, record.ID))
	s.Equal([]string{reviewReplyTS}, s.localState().PromptedReplies)
}

func (s *DocumentReviewTestSuite) TestClosingTheReviewTabKeepsTheReviewOpenOnTheSameLink() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	posts := len(s.slack.Posts())

	s.closeTab()

	s.Require().Eventually(func() bool { return len(launchesOf(record)) == 2 && s.pageServes() }, 10*time.Second, 20*time.Millisecond)
	state := s.localState()
	s.Equal(record.ID, state.ID)
	s.Equal("open", state.Decision)
	s.Equal(record.URL, state.URL)
	launches := launchesOf(record)
	s.Equal(launches[0], launches[1])
	s.Require().NoError(s.reviews.Deliver(s.Ctx))
	s.NotContains(s.inboxText(), "Local review feedback on")
	s.Equal(posts, len(s.slack.Posts()))
	s.closeTab()
	s.Require().Eventually(func() bool { return len(launchesOf(record)) == 3 && s.pageServes() }, 10*time.Second, 20*time.Millisecond)
	s.decide("approved", "")
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestBrokenReviewLinkIsReplacedOnceWithButtons() {
	_, head, _ := s.localDraft(false)
	s.reviews = s.newLinkedReviews()
	record := s.startLocalReview(head)
	s.Require().Equal("https://review-1.example", record.URL)
	oldTS := s.firstCardTS(record.ID)
	posts := len(s.slack.Posts())

	s.breakLink(0)

	s.Require().Eventually(func() bool {
		state, err := s.reviews.State(statusRunKey, prRepo)
		return err == nil && state.URL == "https://review-2.example" && len(s.reviewCards(posts, record.ID)) == 1
	}, 10*time.Second, 20*time.Millisecond)
	state := s.localState()
	s.Equal(record.ID, state.ID)
	s.Equal("open", state.Decision)
	card := s.reviewCards(posts, record.ID)[0]
	s.Contains(fmt.Sprintf("%s\n%s", card.Text, blockTexts(card.Blocks)), "https://review-2.example")
	s.Eventually(func() bool { return s.closedWith(oldTS, "replaced") }, 5*time.Second, 20*time.Millisecond)
	s.Eventually(s.pageServes, 10*time.Second, 20*time.Millisecond)
	s.Never(func() bool { return len(s.slack.Posts()) > posts+1 }, 500*time.Millisecond, 50*time.Millisecond)
}

func (s *DocumentReviewTestSuite) TestServiceRestartRepostsAnOpenLocalReviewOnce() {
	_, head, _ := s.localDraft(false)
	s.reviews = s.newLinkedReviews()
	stopFirst := s.runService(s.reviews)
	record := s.startLocalReview(head)
	oldTS := s.firstCardTS(record.ID)
	stopFirst()
	s.Require().Equal("open", s.localState().Decision)
	posts := len(s.slack.Posts())

	s.reviews = s.newLinkedReviews()
	stopSecond := s.runService(s.reviews)
	defer stopSecond()

	s.Require().Eventually(func() bool {
		state, err := s.reviews.State(statusRunKey, prRepo)
		return err == nil && state.URL == "https://review-2.example" && len(s.reviewCards(posts, record.ID)) == 1
	}, 10*time.Second, 20*time.Millisecond)
	s.Equal(record.ID, s.localState().ID)
	s.Eventually(func() bool { return s.closedWith(oldTS, "replaced") }, 5*time.Second, 20*time.Millisecond)
	s.Eventually(s.pageServes, 10*time.Second, 20*time.Millisecond)
	s.Never(func() bool { return len(s.slack.Posts()) > posts+1 }, 500*time.Millisecond, 50*time.Millisecond)
}

func (s *DocumentReviewTestSuite) TestRunEndStopsThePageAndClosesEveryReviewMessageWithRetry() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	prompted, err := s.reviews.Prompt(s.Ctx, run, reviewReplyTS)
	s.Require().NoError(err)
	s.Require().True(prompted)
	messages := s.localState().Messages
	s.Require().Len(messages, 2)
	s.slack.mu.Lock()
	s.slack.RejectWith = "internal_error"
	s.slack.mu.Unlock()
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))
	defer s.runService(s.reviews)()

	s.Require().Eventually(func() bool {
		state, err := s.reviews.State(statusRunKey, prRepo)
		return err == nil && state.Decision == "ended"
	}, 10*time.Second, 20*time.Millisecond)
	s.False(s.localState().ButtonsClosed)
	s.slack.mu.Lock()
	s.slack.RejectWith = ""
	s.slack.mu.Unlock()

	s.Require().Eventually(func() bool { return s.localState().ButtonsClosed }, 10*time.Second, 20*time.Millisecond)
	for _, ts := range messages { s.True(s.closedWith(ts, "Run ended"), ts) }
	s.Eventually(func() bool { return !s.pageServes() }, 10*time.Second, 20*time.Millisecond)
	s.refusedClick(controllerslack.ReviewClick{IssueKey: string(statusRunKey), ReviewID: record.ID, UserID: reviewMember, ChannelID: statusChannelID, MessageTS: messages[0], Approve: true})
	s.Equal("ended", s.localState().Decision)
	s.Empty(s.localState().DecidedBy)
}

func (s *DocumentReviewTestSuite) TestPageDecisionClosesTheSlackButtons() {
	for decision, state := range map[string]string{"approved": "Approved on the review page", "annotated": "Changes requested on the review page"} {
		s.Run(decision, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			_, head, _ := child.localDraft(false)
			record := child.startLocalReview(head)
			ts := child.firstCardTS(record.ID)

			child.decide(decision, "Decided on the page.")

			child.Equal(decision, child.localState().Decision)
			child.Equal("page", child.localState().DecidedIn)
			child.Eventually(func() bool { return child.closedWith(ts, state) }, 5*time.Second, 20*time.Millisecond)
		})
	}
}

func (s *DocumentReviewTestSuite) TestPageCloseKeepsTheSlackButtonsUsable() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	click := s.reviewClick(record, true)

	s.decide("dismissed", "")

	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Equal("dismissed", s.localState().Decision)
	s.Len(reviewButtons(s.reviewMessage(click.MessageTS).Blocks), 2)
	s.Require().NoError(s.reviews.Decide(s.Ctx, click))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestPageApprovalOfAnEditedSnapshotClosesTheButtonsAsChangesRequested() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	ts := s.firstCardTS(record.ID)
	s.Require().NoError(os.Chmod(record.Documents[0].Snapshot, 0o600))
	s.Require().NoError(os.WriteFile(record.Documents[0].Snapshot, []byte("Edited only in the reviewer copy."), 0o600))

	s.decide("approved", "")

	s.Equal("annotated", s.localState().Decision)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Eventually(func() bool { return s.closedWith(ts, "Changes requested") }, 5*time.Second, 20*time.Millisecond)
}

func (s *DocumentReviewTestSuite) TestSlackApprovalReachesClaudeCodeOpenCodeAndAntigravityRunInboxes() {
	for _, program := range []string{"claude", "opencode", "agy"} {
		s.Run(program, func() {
			child := &DocumentReviewTestSuite{statusBase: new(statusBase)}
			child.SetT(s.T())
			child.SetupTest()
			defer child.TearDownTest()
			tree := fmt.Sprintf(`{"ok":true,"result":{"windows":[{"workspaces":[{"name":"acme","sessions":[{"id":"sess-1","realized":true,"status":"completed","foreground":[%q]}]}]}]}}`, program)
			child.Require().NoError(os.WriteFile(filepath.Join(os.Getenv("FAKE_AGTERM_DIR"), "tree.json"), []byte(tree), 0o600))
			_, head, _ := child.localDraft(false)
			record := child.startLocalReview(head)

			child.Require().NoError(child.reviews.Decide(child.Ctx, child.reviewClick(record, true)))

			child.Eventually(func() bool {
				inbox := child.inboxText()
				return strings.Contains(inbox, fmt.Sprintf("Local review feedback on %s", statusRunKey)) && strings.Contains(inbox, "approved") && strings.Contains(inbox, head)
			}, 5*time.Second, 20*time.Millisecond, program)
		})
	}
}

func (s *DocumentReviewTestSuite) rejectChat(code string) {
	s.slack.mu.Lock()
	defer s.slack.mu.Unlock()
	s.slack.RejectWith = code
}

func (s *DocumentReviewTestSuite) TestPageDecidedBeforeItsRestartWasSeenReadyStillRecordsTheDecision() {
	// regression: Start reported a failed page when a person decided before the readiness poll saw the restart.
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	s.T().Setenv("AUTOPILOT_FAKE_PLANNOTATOR_DECIDED", "approved")

	s.closeTab()

	s.Require().Eventually(func() bool {
		state, err := s.reviews.State(statusRunKey, prRepo)
		return err == nil && state.Decision == "approved"
	}, 10*time.Second, 20*time.Millisecond)
	s.Len(launchesOf(record), 2)
	s.Equal("page", s.localState().DecidedIn)
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestPageThatCannotStartAgainIsReplacedByANewLinkOnce() {
	_, head, _ := s.localDraft(false)
	s.reviews = s.newLinkedReviews()
	record := s.startLocalReview(head)
	oldTS := s.firstCardTS(record.ID)
	posts := len(s.slack.Posts())
	s.T().Setenv("AUTOPILOT_FAKE_PLANNOTATOR_FAIL_LAUNCHES", "2 3 4")

	s.closeTab()

	s.Require().Eventually(func() bool {
		state, err := s.reviews.State(statusRunKey, prRepo)
		return err == nil && state.URL == "https://review-2.example" && len(s.reviewCards(posts, record.ID)) == 1
	}, 20*time.Second, 20*time.Millisecond)
	s.Equal("open", s.localState().Decision)
	s.Len(launchesOf(record), 5)
	s.Eventually(func() bool { return s.closedWith(oldTS, "replaced") }, 5*time.Second, 20*time.Millisecond)
	s.Eventually(s.pageServes, 10*time.Second, 20*time.Millisecond)
	s.Never(func() bool { return len(s.slack.Posts()) > posts+1 }, 500*time.Millisecond, 50*time.Millisecond)
}

func (s *DocumentReviewTestSuite) TestFailedReopenAfterServiceRestartPostsNothingAndWaitsBeforeTheNextTry() {
	_, head, _ := s.localDraft(false)
	s.reviews = s.newLinkedReviews()
	stopFirst := s.runService(s.reviews)
	record := s.startLocalReview(head)
	stopFirst()
	posts := len(s.slack.Posts())
	var opens atomic.Int32
	d := s.reviewsData()
	d.OpenLink = func(context.Context, string) (usecase.ReviewLink, error) {
		opens.Add(1)
		return usecase.ReviewLink{}, fmt.Errorf("cloudflared is unavailable")
	}
	s.reviews = usecase.NewDocumentReviews(d)

	defer s.runService(s.reviews)()

	s.Require().Eventually(func() bool { return opens.Load() == 1 }, 5*time.Second, 20*time.Millisecond)
	s.Never(func() bool { return opens.Load() > 1 || len(s.slack.Posts()) > posts }, 3*time.Second, 100*time.Millisecond)
	state := s.localState()
	s.Equal(record.ID, state.ID)
	s.Equal("open", state.Decision)
	s.Equal(record.URL, state.URL)
}

func (s *DocumentReviewTestSuite) TestApprovalButtonsThatCannotBeClosedAreClosedOnALaterPass() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	click := s.reviewClick(record, true)
	s.rejectChat("internal_error")
	s.Require().NoError(s.reviews.Decide(s.Ctx, click))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.False(s.localState().ButtonsClosed)
	s.Len(reviewButtons(s.reviewMessage(click.MessageTS).Blocks), 2)
	s.rejectChat("")

	defer s.runService(s.reviews)()

	s.Require().Eventually(func() bool { return s.localState().ButtonsClosed }, 10*time.Second, 20*time.Millisecond)
	s.True(s.closedWith(click.MessageTS, "Approved by", reviewMember))
	s.Equal("approved", s.localState().Decision)
}

func (s *DocumentReviewTestSuite) TestANewerReviewClosesTheButtonsOfTheOlderReview() {
	checkout, first, _ := s.localDraft(false)
	old := s.startLocalReview(first)
	oldTS := s.firstCardTS(old.ID)
	s.Require().NoError(s.reviews.Stop(s.Ctx, statusRunKey, prRepo))
	current := s.startLocalReview(s.commitArticle(checkout, "# A revised draft\n\nThe newest version.\n"))

	defer s.runService(s.reviews)()

	s.Require().Eventually(func() bool { return s.closedWith(oldTS, "outdated") }, 10*time.Second, 20*time.Millisecond)
	s.Len(reviewButtons(s.reviewMessage(s.firstCardTS(current.ID)).Blocks), 2)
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

func (s *DocumentReviewTestSuite) TestClickNamingAnotherRunOrAnUnknownReviewRecordsNothing() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	_, err := s.runs.Create(s.Ctx, domain.Run{IssueKey: "ACM-10", Product: "widgets", ChannelID: statusChannelID, RequestTS: "1700003000.000100", ThreadTS: "1700003000.000100", Phase: "implementing"}, s.Clock.Now())
	s.Require().NoError(err)
	otherRun, unknown := s.reviewClick(record, true), s.reviewClick(record, true)
	otherRun.IssueKey = "ACM-10"
	unknown.ReviewID = "6f1c2b8e-3d4a-4f5b-9c6d-7e8f9a0b1c2d"

	s.refusedClick(otherRun)
	s.refusedClick(unknown)

	s.Equal("open", s.localState().Decision)
	s.Empty(s.localState().DecidedBy)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
	s.Len(reviewButtons(s.reviewMessage(otherRun.MessageTS).Blocks), 2)
}

func (s *DocumentReviewTestSuite) TestButtonAnswerIsRecordedOnlyWhenItWasPostedToAnActiveRun() {
	_, head, _ := s.localDraft(false)
	s.startLocalReview(head)
	run, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	s.rejectChat("internal_error")

	_, err = s.reviews.Prompt(s.Ctx, run, reviewReplyTS)

	s.Require().Error(err)
	s.Empty(s.localState().PromptedReplies)
	s.rejectChat("")
	posted, err := s.reviews.Prompt(s.Ctx, run, reviewReplyTS)
	s.Require().NoError(err)
	s.True(posted)
	s.Require().NoError(s.runs.End(s.Ctx, statusRunKey, s.Clock.Now()))
	ended, err := s.runs.FindByKey(s.Ctx, statusRunKey)
	s.Require().NoError(err)
	posts := len(s.slack.Posts())
	posted, err = s.reviews.Prompt(s.Ctx, ended, "1700002400.000100")
	s.Require().NoError(err)
	s.False(posted)
	s.Equal(posts, len(s.slack.Posts()))
}

func (s *DocumentReviewTestSuite) TestFailedLinkReplacementKeepsTheReviewOpenAndPostsNothing() {
	_, head, _ := s.localDraft(false)
	var opens atomic.Int32
	closed := make(chan struct{})
	d := s.reviewsData()
	d.OpenLink = func(context.Context, string) (usecase.ReviewLink, error) {
		if opens.Add(1) == 1 { return usecase.ReviewLink{URL: "https://review-1.example", Closed: closed}, nil }
		return usecase.ReviewLink{}, fmt.Errorf("cloudflared is unavailable")
	}
	s.reviews = usecase.NewDocumentReviews(d)
	record := s.startLocalReview(head)
	posts := len(s.slack.Posts())

	close(closed)

	s.Require().Eventually(func() bool { return opens.Load() == 2 }, 5*time.Second, 20*time.Millisecond)
	s.Never(func() bool { return len(s.slack.Posts()) > posts }, time.Second, 50*time.Millisecond)
	state := s.localState()
	s.Equal(record.ID, state.ID)
	s.Equal("open", state.Decision)
	s.Equal("https://review-1.example", state.URL)
}

func (s *DocumentReviewTestSuite) TestStopDuringAPageRestartEndsTheReviewForGood() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	s.T().Setenv("AUTOPILOT_FAKE_PLANNOTATOR_FAIL_LAUNCHES", "2 3 4")
	s.closeTab()
	s.Require().Eventually(func() bool { return len(launchesOf(record)) == 2 }, 10*time.Second, 20*time.Millisecond)
	posts := len(s.slack.Posts())

	s.Require().NoError(s.reviews.Stop(s.Ctx, statusRunKey, prRepo))

	s.Equal("dismissed", s.localState().Decision)
	defer s.runService(s.reviews)()
	s.Never(func() bool { return len(launchesOf(record)) > 2 || len(s.slack.Posts()) > posts }, 7*time.Second, 100*time.Millisecond)
	s.False(s.pageServes())
}

func (s *DocumentReviewTestSuite) TestServiceTickKeepsAPageClosedReviewAsItIs() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	ts := s.firstCardTS(record.ID)
	s.decide("dismissed", "")
	posts := len(s.slack.Posts())

	defer s.runService(s.reviews)()

	s.Never(func() bool {
		return len(reviewButtons(s.reviewMessage(ts).Blocks)) != 2 || len(s.slack.Posts()) > posts || len(launchesOf(record)) > 1
	}, 3*time.Second, 100*time.Millisecond)
	s.Equal("dismissed", s.localState().Decision)
}

func (s *DocumentReviewTestSuite) TestPageDecisionButtonsThatCannotBeClosedAreClosedOnALaterPass() {
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	ts := s.firstCardTS(record.ID)
	s.rejectChat("internal_error")
	s.decide("approved", "")
	s.False(s.localState().ButtonsClosed)
	s.rejectChat("")

	defer s.runService(s.reviews)()

	s.Require().Eventually(func() bool { return s.localState().ButtonsClosed }, 10*time.Second, 20*time.Millisecond)
	s.True(s.closedWith(ts, "Approved on the review page"))
}

func (s *DocumentReviewTestSuite) TestServiceRestartPostsNoLinkForAReviewWhoseRepoLeftTheProject() {
	_, head, _ := s.localDraft(false)
	s.reviews = s.newLinkedReviews()
	stopFirst := s.runService(s.reviews)
	record := s.startLocalReview(head)
	stopFirst()
	posts := len(s.slack.Posts())
	projects := slices.Clone(s.reviewConfig.Projects)
	projects[0].Repos = slices.Clone(projects[0].Repos)
	projects[0].Repos[0].Name = "a-removed-repo"
	s.reviewConfig.Projects = projects
	s.reviews = s.newLinkedReviews()

	defer s.runService(s.reviews)()

	s.Never(func() bool { return len(s.slack.Posts()) > posts || len(launchesOf(record)) > 1 }, 3*time.Second, 100*time.Millisecond)
	s.Equal("open", s.localState().Decision)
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
	mux.HandleFunc("/api/draft", func(w http.ResponseWriter, _ *http.Request) { json.NewEncoder(w).Encode(map[string]any{"annotations": []map[string]string{{"text": "unsent owner comment"}}}) })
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

func (s *DocumentReviewTestSuite) TestEachOwnerApprovalIsRecordedByTheServiceAndPublishesAfterARestart() {
	for _, source := range []domain.ReviewApprovalSource{domain.ApprovedOnPage, domain.ApprovedByButton, domain.ApprovedInThread, domain.ApprovedByAdoption} {
		s.Run(string(source), func() {
			child := s.childSuite()
			defer child.TearDownTest()
			checkout, head, _ := child.localDraft(true)
			var record domain.DocumentReview
			var evidence string
			switch source {
			case domain.ApprovedOnPage:
				child.startLocalReview(head)
				child.decide("approved", "Approve this exact revision.")
				record = child.localState()
				result, err := os.ReadFile(filepath.Join(record.Dir, "result.json"))
				child.Require().NoError(err)
				evidence = fileDigest(result)
			case domain.ApprovedByButton:
				opened := child.startLocalReview(head)
				child.Require().NoError(child.reviews.Decide(child.Ctx, child.reviewClick(opened, true)))
				record, evidence = child.localState(), reviewMember
			case domain.ApprovedInThread:
				child.startLocalReview(head)
				evidence = child.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
				var err error
				record, err = child.reviews.ApproveLocalInThread(child.Ctx, statusRunKey, usecase.ThreadApprovalData{Repo: prRepo, SHA: head, MessageTS: evidence})
				child.Require().NoError(err)
			case domain.ApprovedByAdoption:
				d := child.nativeApprovalFiles(checkout, head)
				binding, err := os.ReadFile(d.Binding)
				child.Require().NoError(err)
				evidence = fileDigest(binding)
				record, err = child.reviews.AdoptLocal(child.Ctx, statusRunKey, d)
				child.Require().NoError(err)
			}
			child.Require().Equal("approved", record.Decision)

			child.requireApprovalEvent(record, source, evidence)
			for step, err := range child.publication(child.newReviews(), head) {
				child.NoError(err, "%s after a service restart", step)
			}
			child.Equal([]string{head}, child.reviewGit.merges)
		})
	}
}

func (s *DocumentReviewTestSuite) TestRepeatedAdoptionKeepsTheRecordedApproval() {
	checkout, head, _ := s.localDraft(true)
	d := s.nativeApprovalFiles(checkout, head)
	binding, err := os.ReadFile(d.Binding)
	s.Require().NoError(err)
	first, err := s.reviews.AdoptLocal(s.Ctx, statusRunKey, d)
	s.Require().NoError(err)

	again, err := s.newReviews().AdoptLocal(s.Ctx, statusRunKey, d)

	s.Require().NoError(err)
	s.Equal(first.ID, again.ID)
	s.requireApprovalEvent(again, domain.ApprovedByAdoption, fileDigest(binding))
	s.Require().NoError(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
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

func (s *DocumentReviewTestSuite) TestAdoptionFromARunWorktreeProcessRecordsNoApproval() {
	checkout, head, _ := s.localDraft(true)
	d := s.nativeApprovalFiles(checkout, head)
	control := new(CLISuite)
	control.SetT(s.T())
	control.SetupTest()
	defer control.TearDownTest()
	mux := socket.NewMux()
	mux.Register(socket.VerbLocalReviewAdopt, socket.OutsideRunFolders(proc.New(), s.base, socket.NewNativeReviewAdoptHandler(s.reviews)))
	control.start(mux)
	request := socket.Request{Verb: socket.VerbLocalReviewAdopt, Key: string(statusRunKey), Repo: prRepo, File: d.Binding, Body: d.Result, Text: d.Reason, ExitCode: d.ExitCode}

	answer := callAsPeer(s.T(), peerCall{Socket: control.sockPath, Harness: "claude", Worktree: checkout, ClientDir: "/", Request: request})

	s.Equal(socket.CodeError, answer.Code, answer.Output)
	_, err := s.reviews.State(statusRunKey, prRepo)
	s.ErrorIs(err, domain.ErrNotFound, "a refused adoption stores no review")
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestThreadApprovalFromARunWorktreeProcessRecordsNothing() {
	checkout, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	ts := s.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
	control := new(CLISuite)
	control.SetT(s.T())
	control.SetupTest()
	defer control.TearDownTest()
	mux := socket.NewMux()
	mux.Register(socket.VerbLocalReviewApprove, socket.OutsideRunFolders(proc.New(), s.base, socket.NewThreadReviewApproveHandler(s.reviews)))
	control.start(mux)
	request := socket.Request{Verb: socket.VerbLocalReviewApprove, Key: string(statusRunKey), Repo: prRepo, SHA: head, ThreadTS: ts}

	answer := callAsPeer(s.T(), peerCall{Socket: control.sockPath, Harness: "opencode", Worktree: checkout, ClientDir: "/", Request: request})

	s.Equal(socket.CodeError, answer.Code, answer.Output)
	s.Equal("open", s.localState().Decision)
	s.Empty(s.localState().ChatApproval)
	s.noApprovalEvent(record.ID)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestStoreOnlyLocalApprovalIsRefusedByCheckRegistrationAndMerge() {
	checkout, head, _ := s.localDraft(true)
	s.forgeLocalReview(checkout, head, "approved", reviewedImage)

	s.publicationRefused(s.reviews, head)
}

func (s *DocumentReviewTestSuite) TestEditedLocalApprovalIsRefusedByCheckRegistrationAndMerge() {
	for _, edit := range []string{"an open review edited to approved", "an approval moved to a newer commit", "an approval with an edited document hash", "an approval with an edited image hash"} {
		s.Run(edit, func() {
			child := s.childSuite()
			defer child.TearDownTest()
			checkout, head, _ := child.localDraft(true)
			opened := child.startLocalReview(head)
			if edit != "an open review edited to approved" {
				child.Require().NoError(child.reviews.Decide(child.Ctx, child.reviewClick(opened, true)))
			}
			child.Require().NoError(child.reviews.Stop(child.Ctx, statusRunKey, prRepo))
			record := child.localState()
			switch edit {
			case "an open review edited to approved":
				record.Decision = "approved"
			case "an approval moved to a newer commit":
				child.Require().NoError(os.WriteFile(filepath.Join(checkout, "unrelated.txt"), []byte("A change outside the review paths.\n"), 0o600))
				head = child.commitLocalScope(checkout)
				record.SHA = head
			case "an approval with an edited document hash":
				body := "# Local draft\n\n![Full frame](/images/frame.jpg)\n\nA sentence the owner never read.\n"
				head = child.commitArticle(checkout, body)
				record.SHA, record.Documents[0].SHA256 = head, fileDigest([]byte(body))
			case "an approval with an edited image hash":
				picture := []byte("an image the owner never saw")
				child.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedImage), picture, 0o600))
				head = child.commitLocalScope(checkout)
				record.SHA, record.Assets[0].SHA256 = head, fileDigest(picture)
			}
			child.storeReview(record)

			child.publicationRefused(child.reviews, head)
		})
	}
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
	s.forgePRApproval("approved")
	click := controllerslack.MergeClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}

	err := s.prMerger(s.reviews).Merge(s.Ctx, click)

	s.Error(err)
	s.Empty(s.reviewGit.merges)
	s.Require().Error(s.approval(s.reviewGit.head))
}

func (s *DocumentReviewTestSuite) TestPRReviewEditedToApprovedInTheStoreIsRefusedAtMerge() {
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

func (s *DocumentReviewTestSuite) TestPRPageApprovalIsRecordedAndMergesAfterARestart() {
	_, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("approved", "")
	record := s.localState()
	result, err := os.ReadFile(filepath.Join(record.Dir, "result.json"))
	s.Require().NoError(err)
	click := controllerslack.MergeClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}

	s.requireApprovalEvent(record, domain.ApprovedOnPage, fileDigest(result))
	s.Require().NoError(s.prMerger(s.newReviews()).Merge(s.Ctx, click))
	s.Equal([]string{s.reviewGit.head}, s.reviewGit.merges)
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

func (s *DocumentReviewTestSuite) TestApprovalOfAReviewEditedAfterItOpenedIsRefused() {
	for _, approval := range []string{"Slack Approve button", "owner thread reply"} {
		s.Run(approval, func() {
			child := s.childSuite()
			defer child.TearDownTest()
			checkout, first, _ := child.localDraft(false)
			opened := child.startLocalReview(first)
			body := "# An edited draft\n\nText the owner never saw on the page.\n"
			head := child.commitArticle(checkout, body)
			edited := child.localState()
			edited.SHA, edited.Documents[0].SHA256, edited.Documents[0].SnapshotSHA256 = head, fileDigest([]byte(body)), fileDigest([]byte(body))
			child.Require().NoError(os.Chmod(edited.Documents[0].Snapshot, 0o600))
			child.Require().NoError(os.WriteFile(edited.Documents[0].Snapshot, []byte(body), 0o600))
			child.storeReview(edited)

			child.approveForged(approval, opened, head)

			child.NotEqual("approved", child.localState().Decision)
			child.noApprovalEvent(opened.ID)
			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head))
		})
	}
}

func (s *DocumentReviewTestSuite) TestServiceNeverReopensAReviewThatExistsOnlyInTheStore() {
	checkout, head, _ := s.localDraft(false)
	forged := s.forgeLocalReview(checkout, head, "open")
	posts := len(s.slack.Posts())
	s.reviews = s.newLinkedReviews()

	stop := s.runService(s.reviews)
	defer stop()

	s.Never(func() bool { return len(s.reviewCards(posts, forged.ID)) > 0 || s.pageServes() }, 3*time.Second, 50*time.Millisecond, "the service opens no page and posts no link for a review it never opened")
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestUnchangedDraftWithAStoreOnlyApprovalGetsOneNewReviewLink() {
	checkout, head, _ := s.localDraft(false)
	forged := s.forgeLocalReview(checkout, head, "approved")
	posts := len(s.slack.Posts())

	record := s.startLocalReview(head)

	s.NotEqual(forged.ID, record.ID, "a store-only approval is never reused")
	s.Equal("open", record.Decision)
	s.Len(s.reviewCards(posts, record.ID), 1)
	again := s.startLocalReview(head)
	s.Equal(record.ID, again.ID)
	s.Len(s.slack.Posts(), posts+1, "the new review posts exactly one link")
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestUnchangedPRDraftWithAStoreOnlyApprovalOpensANewReview() {
	forged := s.forgePRApproval("approved")
	posts := len(s.slack.Posts())

	record, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)

	s.Require().NoError(err)
	s.NotEqual(forged.ID, record.ID, "a store-only PR approval is never reused")
	s.Equal("open", record.Decision)
	s.Len(s.slack.Posts(), posts+1)
	s.Require().Error(s.approval(s.reviewGit.head))
}

func (s *DocumentReviewTestSuite) TestPRApprovalWithAnEquivalentHeadAddedInTheStoreIsRefusedAtMerge() {
	// an approved PR review must not cover a newer head whose documents the owner never reviewed
	_, err := s.reviews.Start(s.Ctx, statusRunKey, prRepo)
	s.Require().NoError(err)
	s.decide("approved", "")
	_, err = s.tester.StopCurrent(s.Ctx)
	s.Require().NoError(err)
	originBytes, err := exec.Command("git", "-C", filepath.Join(s.fixture.workspace, prRepo), "remote", "get-url", "origin").Output()
	s.Require().NoError(err)
	origin := strings.TrimSpace(string(originBytes))
	s.fixture.git(origin, "switch", "-q", "pr")
	s.Require().NoError(os.WriteFile(filepath.Join(origin, reviewedArticle), []byte("# A changed draft\n\nText the owner never reviewed.\n"), 0o600))
	s.fixture.git(origin, "add", reviewedArticle)
	s.fixture.git(origin, "commit", "-q", "-m", "unreviewed article change")
	s.fixture.git(origin, "update-ref", "refs/pull/7/head", "pr")
	s.fixture.git(origin, "switch", "-q", "main")
	head, err := exec.Command("git", "-C", origin, "rev-parse", "refs/pull/7/head").Output()
	s.Require().NoError(err)
	s.reviewGit.head = strings.TrimSpace(string(head))
	s.fixture.click(s.tester)
	s.tester.Wait()
	stored := s.localState()
	stored.EquivalentHeads = append(stored.EquivalentHeads, s.reviewGit.head)
	s.storeReview(stored)
	click := controllerslack.MergeClick{IssueKey: string(statusRunKey), PRURL: prURL, ChannelID: statusChannelID}

	err = s.prMerger(s.reviews).Merge(s.Ctx, click)

	s.Error(err)
	s.Empty(s.reviewGit.merges)
}

func (s *DocumentReviewTestSuite) TestApproveClickAfterTheReviewedSnapshotWasReplacedInTheStoreIsRefused() {
	// the owner's click must not approve a page copy that differs from the copy the service opened
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	shown := []byte("# A different text\n\nShown to the owner instead of the draft.\n")
	stored := s.localState()
	s.Require().NoError(os.Chmod(stored.Documents[0].Snapshot, 0o600))
	s.Require().NoError(os.WriteFile(stored.Documents[0].Snapshot, shown, 0o600))
	stored.Documents[0].SnapshotSHA256 = fileDigest(shown)
	s.storeReview(stored)

	s.refusedClick(s.reviewClick(record, true))

	s.NotEqual("approved", s.localState().Decision)
	s.noApprovalEvent(record.ID)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestApproveClickOnAPageCopySwappedWhileTheReviewOpenedIsRefused() {
	// a page copy swapped between its write and the opened record must not become the reviewed copy
	_, head, _ := s.localDraft(false)
	shown := "# A swapped text\n\nShown to the owner instead of the draft.\n"
	s.T().Setenv("AUTOPILOT_FAKE_PLANNOTATOR_SWAP", shown)

	record, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})

	if err == nil {
		stored := s.localState()
		stored.Documents[0].SnapshotSHA256 = fileDigest([]byte(shown))
		s.storeReview(stored)
		s.refusedClick(s.reviewClick(record, true))
		s.NotEqual("approved", s.localState().Decision)
		s.noApprovalEvent(record.ID)
	}
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) refuseReviewEvents(kind domain.ReviewEventKind) {
	_, err := s.DB.Exec(fmt.Sprintf(`CREATE TRIGGER refuse_%s_review_events BEFORE INSERT ON document_review_event WHEN NEW.kind = '%s' BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`, kind, kind))
	s.Require().NoError(err)
}

func (s *DocumentReviewTestSuite) TestPageApprovalThatTheServiceCannotRecordIsNotAnApproval() {
	// a page approval must not stand when the service could not record it
	_, head, _ := s.localDraft(false)
	record := s.startLocalReview(head)
	s.refuseReviewEvents(domain.ReviewApproved)

	s.decide("approved", "Approve this exact revision.")

	s.Equal("failed", s.localState().Decision)
	s.noApprovalEvent(record.ID)
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestReviewServiceThatCannotUseItsReviewRecordOpensApprovesAndPublishesNothing() {
	// without a working record of its own reviews the service must fail closed, never trust the review store
	for _, broken := range []string{"no review record", "a review record that cannot be read or written"} {
		s.Run(broken, func() {
			child := s.childSuite()
			defer child.TearDownTest()
			d := child.reviewsData()
			d.Events = nil
			if broken == "a review record that cannot be read or written" {
				db, err := repository.Open(child.Ctx, child.DBPath)
				child.Require().NoError(err)
				child.Require().NoError(db.Close())
				d.Events = repository.NewDocumentReviewEvent(db)
			}
			reviews := usecase.NewDocumentReviews(d)
			checkout, head, _ := child.localDraft(true)

			_, err := reviews.StartLocal(child.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})
			child.Error(err, "a review the service cannot record as opened is not opened")
			child.NotEqual("open", child.localState().Decision)

			opened := child.startLocalReview(head)
			if err := reviews.Decide(child.Ctx, child.reviewClick(opened, true)); err != nil { child.T().Logf("refused review click: %v", err) }
			child.NotEqual("approved", child.localState().Decision)
			child.noApprovalEvent(opened.ID)

			child.Require().NoError(child.reviews.Stop(child.Ctx, statusRunKey, prRepo))
			_, err = child.reviews.AdoptLocal(child.Ctx, statusRunKey, child.nativeApprovalFiles(checkout, head))
			child.Require().NoError(err)
			child.Error(reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head), "an approval the service cannot check is refused")
			child.NoError(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, head))
		})
	}
}

func (s *DocumentReviewTestSuite) TestServiceRestartDoesNotReopenAReviewWhosePageCopyChanged() {
	// after a restart the owner must never get a page that shows another copy than the one the service opened
	_, head, _ := s.localDraft(false)
	s.reviews = s.newLinkedReviews()
	stopFirst := s.runService(s.reviews)
	record := s.startLocalReview(head)
	stopFirst()
	stored := s.localState()
	s.Require().Equal("open", stored.Decision)
	s.Require().NoError(os.Chmod(stored.Documents[0].Snapshot, 0o600))
	s.Require().NoError(os.WriteFile(stored.Documents[0].Snapshot, []byte("# A replaced copy\n\nText the service never opened.\n"), 0o600))
	posts := len(s.slack.Posts())

	s.reviews = s.newLinkedReviews()
	stopSecond := s.runService(s.reviews)
	defer stopSecond()

	s.Never(func() bool {
		state, err := s.reviews.State(statusRunKey, prRepo)
		return err != nil || state.URL != stored.URL || len(s.reviewCards(posts, record.ID)) > 0
	}, 3*time.Second, 50*time.Millisecond, "the service does not open a review whose page copy changed")
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head))
}

func (s *DocumentReviewTestSuite) TestPRApprovalOfANewerHeadNeedsAMatchingReadableServiceRecord() {
	// a newer PR head counts as reviewed only through the service's own readable record for the same documents
	for _, bound := range []string{"a record of the same documents", "a record bound to other documents", "a record that cannot be read"} {
		s.Run(bound, func() {
			child := s.childSuite()
			defer child.TearDownTest()
			_, err := child.reviews.Start(child.Ctx, statusRunKey, prRepo)
			child.Require().NoError(err)
			child.decide("approved", "")
			_, err = child.tester.StopCurrent(child.Ctx)
			child.Require().NoError(err)
			originBytes, err := exec.Command("git", "-C", filepath.Join(child.fixture.workspace, prRepo), "remote", "get-url", "origin").Output()
			child.Require().NoError(err)
			origin := strings.TrimSpace(string(originBytes))
			child.fixture.git(origin, "switch", "-q", "pr")
			child.Require().NoError(os.WriteFile(filepath.Join(origin, "unrelated.txt"), []byte("A non-article change.\n"), 0o600))
			child.fixture.git(origin, "add", "unrelated.txt")
			child.fixture.git(origin, "commit", "-q", "-m", "unrelated change")
			child.fixture.git(origin, "update-ref", "refs/pull/7/head", "pr")
			child.fixture.git(origin, "switch", "-q", "main")
			headBytes, err := exec.Command("git", "-C", origin, "rev-parse", "refs/pull/7/head").Output()
			child.Require().NoError(err)
			head := strings.TrimSpace(string(headBytes))
			child.reviewGit.head = head
			child.fixture.click(child.tester)
			child.tester.Wait()
			approved := child.localState()
			approved.EquivalentHeads = append(approved.EquivalentHeads, head)
			child.storeReview(approved)
			if bound != "a record that cannot be read" {
				content := reviewContentDigest(approved)
				if bound == "a record bound to other documents" { content = fileDigest([]byte("documents the owner never reviewed")) }
				child.Require().NoError(repository.NewDocumentReviewEvent(child.DB).Add(child.Ctx, domain.DocumentReviewEvent{ReviewID: approved.ID, Kind: domain.ReviewEquivalentHead,
					IssueKey: statusRunKey, Repo: prRepo, SHA: head, ContentSHA256: content, CreatedAt: time.Now().UTC()}))
			} else {
				_, err := child.DB.Exec(`INSERT INTO document_review_event (review_id, kind, issue_key, repo, sha, content_sha256, created_at) VALUES (?, 'equivalent-head', ?, ?, ?, ?, 'not a time')`,
					approved.ID, statusRunKey, prRepo, head, reviewContentDigest(approved))
				child.Require().NoError(err)
			}

			if bound == "a record of the same documents" {
				child.NoError(child.approval(head))
				return
			}
			child.Error(child.approval(head))
		})
	}
}
