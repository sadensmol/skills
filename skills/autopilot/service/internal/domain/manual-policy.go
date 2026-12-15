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
	Scope *ManualScopeCorrection `json:"scope,omitempty"`
}

type ManualScopeCorrection struct {
	Purpose string `json:"purpose"`
	Ask Ask `json:"ask"`
	ChannelID string `json:"channel_id"`
	ThreadTS string `json:"thread_ts"`
	ProposalPath string `json:"proposal_path"`
	Proposal string `json:"proposal"`
	CorrectionsPath string `json:"corrections_path"`
	Corrections string `json:"corrections"`
	Issue string `json:"issue"`
	BeforeCriteria string `json:"before_criteria"`
	AfterCriteria string `json:"after_criteria"`
	BeforeHash string `json:"before_hash"`
	AfterHash string `json:"after_hash"`
	Ownership string `json:"ownership"`
	Evidence map[string]string `json:"evidence"`
}

type ManualScopeEdit struct {
	CriterionID string `json:"criterion_id"`
	Field string `json:"field"`
	CaseIndex *int `json:"case_index,omitempty"`
	Kind string `json:"kind,omitempty"`
	Before string `json:"before"`
	After string `json:"after"`
}

type ManualScopeEdits struct {
	Changes []ManualScopeEdit `json:"changes"`
}

type ManualPolicyAudit struct {
	Change ManualPolicyChange `json:"change"`
	Receipt string `json:"receipt"`
	Checkpoint RedBase `json:"checkpoint"`
	CreatedAt time.Time `json:"created_at"`
}
