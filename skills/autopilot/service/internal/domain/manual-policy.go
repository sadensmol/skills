package domain

import (
	"encoding/json"
	"time"
)

type ManualPolicyChange struct {
	IssueKey IssueKey `json:"issue_key"`
	Repo string `json:"repo"`
	SHA string `json:"sha"`
	Checkout string `json:"checkout"`
	RunBase string `json:"run_base"`
	Reason string `json:"reason"`
	Previous RedBase `json:"previous"`
	Next RedBase `json:"next"`
	Criteria json.RawMessage `json:"criteria"`
	QA json.RawMessage `json:"qa"`
}

type ManualPolicyAudit struct {
	Change ManualPolicyChange `json:"change"`
	Receipt string `json:"receipt"`
	Checkpoint RedBase `json:"checkpoint"`
	CreatedAt time.Time `json:"created_at"`
}
