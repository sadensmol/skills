package domain

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"
)

type NativeReviewAdoption struct {
	BindingFile string `json:"binding_file"`
	BindingSHA256 string `json:"binding_sha256"`
	ResultFile string `json:"result_file"`
	ResultSHA256 string `json:"result_sha256"`
	ReviewDocument string `json:"review_document"`
	ReviewSHA256 string `json:"review_sha256"`
	PersistentDataDir string `json:"persistent_data_dir,omitempty"`
	Reason string `json:"reason"`
	ExitCode int `json:"exit_code"`
	RecordedAt time.Time `json:"recorded_at"`
}

type ReviewedDocument struct {
	Path string `json:"path"`
	SHA256 string `json:"sha256"`
	Snapshot string `json:"snapshot"`
	SnapshotSHA256 string `json:"snapshot_sha256,omitempty"`
}

type DocumentReview struct {
	ID string `json:"id"`
	IssueKey IssueKey `json:"issue_key"`
	Repo string `json:"repo"`
	PRURL string `json:"pr_url"`
	SHA string `json:"sha"`
	EquivalentHeads []string `json:"equivalent_heads,omitempty"`
	Local bool `json:"local,omitempty"`
	Dir string `json:"dir"`
	Documents []ReviewedDocument `json:"documents"`
	Assets []ReviewedDocument `json:"assets,omitempty"`
	Decision string `json:"decision"`
	Feedback string `json:"feedback,omitempty"`
	URL string `json:"url,omitempty"`
	Delivered bool `json:"delivered,omitempty"`
	StatusReported bool `json:"status_reported,omitempty"`
	Adoption *NativeReviewAdoption `json:"adoption,omitempty"`
	ChatApproval string `json:"chat_approval,omitempty"`
	DecidedBy string `json:"decided_by,omitempty"`
	DecidedAt time.Time `json:"decided_at,omitzero"`
	DecidedIn string `json:"decided_in,omitempty"`
	Messages []string `json:"messages,omitempty"`
	ClosedMessages []string `json:"closed_messages,omitempty"`
	PromptedReplies []string `json:"prompted_replies,omitempty"`
	ButtonsClosed bool `json:"buttons_closed,omitempty"`
}

// AwaitsDecision reports whether a local review still waits for a person's Approve or Request changes.
func (r DocumentReview) AwaitsDecision() bool {
	return r.Local && (r.Decision == "open" || r.Decision == "dismissed")
}

// ReviewEventKind is what the service saw happen to a document review: it opened the review, the owner approved it,
// or the service verified that a newer head carries the same reviewed documents.
type ReviewEventKind string

const (
	ReviewOpened         ReviewEventKind = "opened"
	ReviewApproved       ReviewEventKind = "approved"
	ReviewEquivalentHead ReviewEventKind = "equivalent-head"
)

// ReviewApprovalSource is the owner action that the service verified for an approval.
type ReviewApprovalSource string

const (
	ApprovedOnPage     ReviewApprovalSource = "review-page"
	ApprovedByButton   ReviewApprovalSource = "slack-button"
	ApprovedInThread   ReviewApprovalSource = "thread-reply"
	ApprovedByAdoption ReviewApprovalSource = "native-adoption"
)

// DocumentReviewEvent is the service's own record of a review it opened or of an owner approval it verified; the
// review store alone never proves an approval.
type DocumentReviewEvent struct {
	ReviewID      string
	Kind          ReviewEventKind
	IssueKey      IssueKey
	Repo          string
	SHA           string
	ContentSHA256 string
	// SnapshotSHA256 digests the page copies of an opened review, as ContentSHA256 digests the reviewed files.
	SnapshotSHA256 string
	Source        ReviewApprovalSource
	Evidence      string
	CreatedAt     time.Time
}

// ContentSHA256 is one digest of every reviewed document and image, by path and hash.
func (r DocumentReview) ContentSHA256() string {
	var lines []string
	for _, doc := range append(append([]ReviewedDocument{}, r.Documents...), r.Assets...) {
		lines = append(lines, fmt.Sprintf("%s\x00%s\n", doc.Path, doc.SHA256))
	}
	slices.Sort(lines)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(lines, ""))))
}

// Matches reports whether the event is about this review's content at the commit sha.
func (e DocumentReviewEvent) Matches(r DocumentReview, sha string) bool {
	return e.ReviewID == r.ID && e.IssueKey == r.IssueKey && e.Repo == r.Repo && e.SHA == sha && e.ContentSHA256 == r.ContentSHA256()
}
