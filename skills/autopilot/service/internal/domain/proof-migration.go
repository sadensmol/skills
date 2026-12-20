package domain

import (
	"encoding/json"
	"reflect"
)

type ProofMigrationFile struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Digest string `json:"digest"`
	Source string `json:"source"`
}

type ProofMigrationBinding struct {
	Receipt string `json:"receipt"`
	ReceiptHash string `json:"receipt_hash"`
	Head string `json:"head"`
	Incoming string `json:"incoming"`
	IndexHash string `json:"index_hash"`
	CriteriaHash string `json:"criteria_hash"`
	OwnershipHash string `json:"ownership_hash"`
	ProofHash string `json:"proof_hash"`
	Files []ProofMigrationFile `json:"files"`
	ArchiveHashes map[string]string `json:"archive_hashes"`
}

type ProofMigrationDisposition struct {
	Reason string `json:"reason"`
	Successors []string `json:"successors"`
	Assertions map[string]string `json:"assertions"`
	Expectations map[string]string `json:"expectations"`
	AfterFormerFailures map[string]string `json:"after_former_failures"`
	Helpers []string `json:"helpers"`
}

type ProofMigrationCarryover struct {
	Original CriterionTest `json:"original"`
	Successors []CriterionTest `json:"successors"`
	Rationale string `json:"rationale"`
}

type ProofMigrationProposal struct {
	Version int `json:"version"`
	Generation string `json:"generation"`
	SHA string `json:"sha"`
	Criteria json.RawMessage `json:"criteria"`
	Ownership json.RawMessage `json:"ownership"`
	Carryover []ProofMigrationCarryover `json:"carryover"`
	Files map[string]ProofMigrationDisposition `json:"files"`
}

type ProofMigrationAudit struct {
	Version int `json:"version"`
	Kind string `json:"kind"`
	BindingHash string `json:"binding_hash"`
	Generation string `json:"generation,omitempty"`
	SHA string `json:"sha,omitempty"`
	ProposalHash string `json:"proposal_hash,omitempty"`
	FailureReport string `json:"failure_report"`
	FailureHash string `json:"failure_hash"`
	Files map[string]ProofMigrationDisposition `json:"files"`
}

type ProofMigrationGeneration struct {
	Version int `json:"version"`
	Revision int `json:"revision"`
	ID string `json:"id"`
	Stage string `json:"stage"`
	Binding ProofMigrationBinding `json:"binding"`
	BindingHash string `json:"binding_hash"`
	AuthorizationHash string `json:"authorization_hash"`
	ArchiveHash string `json:"archive_hash"`
	Predecessor RedBase `json:"predecessor"`
	FailureAudits []NativeAudit `json:"failure_audits"`
	ProposalHash string `json:"proposal_hash,omitempty"`
	Audits []NativeAudit `json:"audits,omitempty"`
	Proof RedBase `json:"proof"`
	Reports map[string]string `json:"reports,omitempty"`
	Gate Verdict `json:"gate"`
	Review NativeAudit `json:"review"`
	Outcome string `json:"outcome,omitempty"`
}

type ProofMigrationState struct {
	Binding ProofMigrationBinding `json:"binding"`
	BindingHash string `json:"binding_hash"`
	Generation *ProofMigrationGeneration `json:"generation,omitempty"`
}

func (p ProofMigrationGeneration) Permits(next ProofMigrationGeneration) bool {
	if next.Version != 1 || next.ID == "" || next.BindingHash == "" || next.AuthorizationHash == "" || next.ArchiveHash == "" {
		return false
	}
	if p.ID == "" {
		_, fixture := next.Predecessor.FixtureCheckpoint()
		return next.Stage == "reserved" && next.Predecessor.TestsSHA != "" && !fixture && len(next.FailureAudits) == 2 &&
			next.Proof.TestsSHA == "" && next.ProposalHash == "" && len(next.Audits) == 0 && next.Outcome == ""
	}
	unchanged := next
	unchanged.Revision, unchanged.Stage = p.Revision, p.Stage
	unchanged.ProposalHash, unchanged.Audits, unchanged.Proof = p.ProposalHash, p.Audits, p.Proof
	unchanged.Reports, unchanged.Gate, unchanged.Review, unchanged.Outcome = p.Reports, p.Gate, p.Review, p.Outcome
	if !reflect.DeepEqual(unchanged, p) { return false }
	for name, hash := range p.Reports {
		if next.Reports[name] != hash { return false }
	}
	if (p.Stage == "accepted" || p.Stage == "gated" || p.Stage == "reviewed") && next.Stage == "accepted" &&
		len(next.Reports) > len(p.Reports) && reflect.DeepEqual(next.Proof, p.Proof) && reflect.DeepEqual(next.Audits, p.Audits) &&
		next.ProposalHash == p.ProposalHash && reflect.DeepEqual(next.Gate, Verdict{}) &&
		reflect.DeepEqual(next.Review, NativeAudit{}) && next.Outcome == "" {
		return true
	}
	if next.Stage == p.Stage && len(next.Reports) > len(p.Reports) && reflect.DeepEqual(next.Proof, p.Proof) &&
		reflect.DeepEqual(next.Audits, p.Audits) && next.ProposalHash == p.ProposalHash &&
		reflect.DeepEqual(next.Gate, p.Gate) && reflect.DeepEqual(next.Review, p.Review) && next.Outcome == p.Outcome {
		return true
	}
	if (p.Stage == "accepted" || p.Stage == "gated" || p.Stage == "reviewed") && next.Stage == "accepted" {
		return next.Proof.TestsSHA != "" && next.ProposalHash != "" && len(next.Audits) == 2 &&
			len(p.Audits) == 2 &&
			next.Audits[0].Invocation != p.Audits[0].Invocation && next.Audits[1].Invocation != p.Audits[1].Invocation &&
			reflect.DeepEqual(next.Gate, Verdict{}) && reflect.DeepEqual(next.Review, NativeAudit{}) && next.Outcome == ""
	}
	switch p.Stage {
	case "reserved":
		if next.Stage == "reserved" {
			return next.ProposalHash == p.ProposalHash && reflect.DeepEqual(next.Proof, p.Proof) &&
				reflect.DeepEqual(next.Audits, p.Audits) && reflect.DeepEqual(next.Gate, p.Gate) && reflect.DeepEqual(next.Review, p.Review) && next.Outcome == p.Outcome
		}
		return next.Stage == "accepted" && next.ProposalHash != "" && next.Proof.TestsSHA != "" &&
			len(next.Audits) == 2 && reflect.DeepEqual(next.Gate, p.Gate) && reflect.DeepEqual(next.Review, p.Review) && next.Outcome == p.Outcome
	case "accepted", "gated":
		if !reflect.DeepEqual(next.Proof, p.Proof) || next.ProposalHash != p.ProposalHash || !reflect.DeepEqual(next.Audits, p.Audits) { return false }
		if next.Stage == "gated" {
			return next.Gate.SHA != "" && reflect.DeepEqual(next.Review, p.Review) && next.Outcome == p.Outcome
		}
		return p.Stage == "gated" && p.Gate.Passed() && next.Stage == "reviewed" &&
			reflect.DeepEqual(next.Gate, p.Gate) && (next.Outcome == "PASS" || next.Outcome == "FAIL")
	}
	return false
}
