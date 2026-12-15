package domain

type FixtureFile struct {
	Path string `json:"path"`
	BeforeBlob string `json:"before_blob"`
	AfterBlob string `json:"after_blob"`
}

type FixtureBinding struct {
	Generation string `json:"generation,omitempty"`
	Before string `json:"before"`
	After string `json:"after"`
	CriteriaHash string `json:"criteria_hash"`
	OwnershipHash string `json:"ownership_hash"`
	Files []FixtureFile `json:"files"`
}

type FixtureAudit struct {
	Binding FixtureBinding `json:"binding"`
	Verdict string `json:"verdict"`
	Assertions map[string]string `json:"assertions"`
	Expectations map[string]string `json:"expectations"`
	AfterFormerFailures map[string]string `json:"after_former_failures"`
}

type NativeAudit struct {
	StartedAt int64 `json:"started_at,omitempty"`
	CompletedAt int64 `json:"completed_at,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	EvidenceHash string `json:"evidence_hash"`
	Harness string `json:"harness"`
	Coordinator string `json:"coordinator"`
	Child string `json:"child"`
	Invocation string `json:"invocation"`
	Write string `json:"write"`
	Completion string `json:"completion"`
	Report string `json:"report"`
	ReportHash string `json:"report_hash"`
}

type FixtureCheckpoint struct {
	Generation string `json:"generation,omitempty"`
	Predecessor string `json:"predecessor,omitempty"`
	Binding FixtureBinding `json:"binding"`
	Audits []NativeAudit `json:"audits"`
	Cases map[string]int `json:"cases"`
	Reports map[string]string `json:"reports"`
	Receipt string `json:"receipt"`
}
