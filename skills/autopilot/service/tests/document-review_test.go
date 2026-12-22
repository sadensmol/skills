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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/config"
	controllerslack "github.com/sadensmol/autopilot/internal/controller/slack"
	"github.com/sadensmol/autopilot/internal/controller/socket"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/gh"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/internal/testslot"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const reviewedArticle = "content/article.md"
const reviewedContent = "# A draft\n\nThe owner reviews this version.\n"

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
	s.reviews = s.newReviews()
	d := s.fixture.testerData("acme", s.reviewConfig)
	d.GH, d.Reviews = s.reviewGit, s.reviews
	s.tester = usecase.NewPRTest(d)
	s.fixture.click(s.tester)
	s.tester.Wait()
	s.Require().Equal(usecase.TestReady, s.fixture.settled(s.tester).Phase)
}

func (s *DocumentReviewTestSuite) newReviews() *usecase.DocumentReviews {
	d := usecase.DocumentReviewsData{
		Dir: s.reviewDir, Workspace: "acme", Registry: s.reviewConfig, Runs: s.runs, Slots: testslot.New(s.fixture.slots),
		GH: s.reviewGit, Slack: slackpost.NewPoster(s.slack.API()), Waker: s.newWaker(), Bin: s.reviewBin, Background: s.Ctx,
		OpenTunnel: func(ctx context.Context, _ string) (string, error) {
			stopped := make(chan struct{})
			s.tunnelStopped = stopped
			go func() { <-ctx.Done(); close(stopped) }()
			return "https://review.example", nil
		},
	}
	if s.reviewConfig.Projects[0].Repos[0].Review.Mode == "local" { d.Slots = nil }
	return usecase.NewDocumentReviews(d)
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
		name string
		arrange func(c *DocumentReviewTestSuite, checkout, head string) (string, string)
	}{
		{"bot message", func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply(statusThreadTS, `"user":"UBOT","bot_id":"BBOT"`, time.Now().Add(time.Second))
		}},
		{"message outside the run thread", func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply("1700009000.000100", `"user":"UOWNER"`, time.Now().Add(time.Second))
		}},
		{"message older than the review", func(c *DocumentReviewTestSuite, _, head string) (string, string) {
			return head, c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(-time.Hour))
		}},
		{"changed draft", func(c *DocumentReviewTestSuite, checkout, _ string) (string, string) {
			c.Require().NoError(os.WriteFile(filepath.Join(checkout, reviewedArticle), []byte("# A changed draft\n"), 0o600))
			c.fixture.git(checkout, "commit", "--quiet", "-am", "unreviewed revision")
			changed, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
			c.Require().NoError(err)
			return strings.TrimSpace(string(changed)), c.threadReply(statusThreadTS, `"user":"UOWNER"`, time.Now().Add(time.Second))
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
			child.Require().Error(child.reviews.RequireLocal(child.Ctx, statusRunKey, prRepo, sha))
		})
	}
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
	s.Equal("interrupted", ended.Decision, "a restart is not the owner's dismissal")
	s.Contains(s.inboxText(), "start it again")
	again, err := s.reviews.StartLocal(s.Ctx, statusRunKey, usecase.LocalReviewData{Repo: prRepo, File: reviewedArticle, SHA: head})

	s.Require().NoError(err)
	s.NotEqual(first.ID, again.ID, "the interrupted review gets a new live review")
	s.Equal(posts+1, len(s.slack.Posts()), "the new link is posted once")
	s.Require().Error(s.reviews.RequireLocal(s.Ctx, statusRunKey, prRepo, head), "an interrupted review never approves")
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
	port, _ := strconv.Atoi(os.Getenv("PLANNOTATOR_PORT"))
	decisions := make(chan map[string]string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/plan", func(w http.ResponseWriter, _ *http.Request) { json.NewEncoder(w).Encode(map[string]any{"gate": true, "filePath": docs[0], "bundle": docs}) })
	mux.HandleFunc("/api/draft", func(w http.ResponseWriter, _ *http.Request) { json.NewEncoder(w).Encode(map[string]any{"annotations": []map[string]string{{"text": "unsent owner comment"}}}) })
	mux.HandleFunc("/api/image", func(w http.ResponseWriter, req *http.Request) { http.ServeFile(w, req, req.URL.Query().Get("path")) })
	for _, decision := range []string{"approve", "feedback", "exit"} {
		mux.HandleFunc(fmt.Sprintf("/api/%s", decision), func(w http.ResponseWriter, req *http.Request) {
			var body map[string]string
			json.NewDecoder(req.Body).Decode(&body)
			outcome := map[string]string{"decision": "annotated", "feedback": body["feedback"]}
			if decision == "approve" { outcome["decision"] = "approved" }
			if decision == "exit" { outcome["decision"] = "dismissed" }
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
