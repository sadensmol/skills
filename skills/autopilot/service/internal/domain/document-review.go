package domain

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
}
