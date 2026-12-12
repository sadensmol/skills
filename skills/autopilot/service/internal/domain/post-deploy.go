package domain

import "time"

type PostDeploy struct {
	ID string `json:"id"`
	IssueKey IssueKey `json:"issue_key"`
	Project string `json:"project"`
	Repo string `json:"repo"`
	Handoff string `json:"handoff"`
	PRURL string `json:"pr_url"`
	MergeSHA string `json:"merge_sha"`
	DeployedSHA string `json:"deployed_sha,omitempty"`
	ChannelID string `json:"channel_id"`
	ThreadTS string `json:"thread_ts"`
	RunBase string `json:"run_base"`
	Ready bool `json:"ready,omitempty"`
	Acknowledged bool `json:"acknowledged,omitempty"`
	LastQueuedAt time.Time `json:"last_queued_at,omitempty"`
}
