package tests

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/internal/usecase"
)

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
