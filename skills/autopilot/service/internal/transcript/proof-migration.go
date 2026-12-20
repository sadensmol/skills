package transcript

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ProofMigrationAuditsData struct {
	Run domain.Run
	Reports []string
	After int64
	Kind string
	BindingHash string
	Generation string
	SHA string
	ProposalHash string
	Expected []domain.NativeAudit
}

func (a Activity) VerifyProofMigrationAudits(ctx context.Context, d ProofMigrationAuditsData) ([]domain.NativeAudit, error) {
	if d.After <= 0 || (d.Kind != "failure" && d.Kind != "carryover") || len(d.Reports) != 2 || d.Reports[0] == d.Reports[1] {
		return nil, errors.New("migration requires fresh independent native QA and reviewer reports")
	}
	hashPattern := regexp.MustCompile(`^[a-f0-9]{64}$`)
	if !hashPattern.MatchString(d.BindingHash) || d.Kind == "carryover" &&
		(!hashPattern.MatchString(d.Generation) || !hashPattern.MatchString(d.ProposalHash) || !regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`).MatchString(d.SHA)) {
		return nil, errors.New("migration requires complete current source and proposal hashes")
	}
	if d.Kind == "failure" && (d.Generation != "" || d.SHA != "" || d.ProposalHash != "") {
		return nil, errors.New("failure attestation cannot claim an accepted successor")
	}
	var result []domain.NativeAudit
	for i, role := range []string{"autopilot-qa", "autopilot-reviewer"} {
		body, err := auditBytes(d.Reports[i])
		if err != nil { return nil, fmt.Errorf("cannot read migration audit: %w", err) }
		var report domain.ProofMigrationAudit
		if err := json.Unmarshal(body, &report); err != nil { return nil, fmt.Errorf("cannot decode migration audit: %w", err) }
		if report.Version != 1 || report.Kind != d.Kind || report.BindingHash != d.BindingHash || report.Generation != d.Generation ||
			report.SHA != d.SHA || report.ProposalHash != d.ProposalHash || report.FailureReport == "" || !hashPattern.MatchString(report.FailureHash) || len(report.Files) == 0 {
			return nil, errors.New("migration audit does not bind the complete current source")
		}
		audit, err := a.nativeAudit(ctx, nativeAuditData{run: d.Run, role: role, report: d.Reports[i], body: body,
			after: d.After, marker: fmt.Sprintf("proof-migration %s", d.Kind), originalRole: true})
		if err != nil { return nil, fmt.Errorf("cannot authenticate migration %s: %w", role, err) }
		if len(d.Expected) != 0 && (len(d.Expected) != 2 || audit.Child != d.Expected[i].Child ||
			audit.Coordinator != d.Expected[i].Coordinator || audit.Harness != d.Expected[i].Harness ||
			audit.Invocation == d.Expected[i].Invocation || audit.Report == d.Expected[i].Report) {
			return nil, errors.New("migration must continue the original QA and reviewer with fresh reports")
		}
		result = append(result, audit)
	}
	if result[0].Child == result[1].Child || result[0].Coordinator != result[1].Coordinator {
		return nil, errors.New("migration audits must come from distinct roles of the original coordinator")
	}
	return result, nil
}

type ProofMigrationApprovalData struct {
	Run domain.Run
	BindingHash string
	Report string
}

type proofMigrationApproval struct {
	Version int `json:"version"`
	BindingHash string `json:"binding_hash"`
	Session string `json:"session"`
	Invocation string `json:"invocation"`
	UserMessages []string `json:"user_messages,omitempty"`
}

func ProofMigrationQuestion(key domain.IssueKey) string {
	return fmt.Sprintf("May I replace %s’s exact-path test constraint with an audited migration that preserves original proof and follows accepted pruning?", key)
}

func (a Activity) VerifyProofMigrationApproval(ctx context.Context, d ProofMigrationApprovalData) (domain.NativeAudit, error) {
	body, err := auditBytes(d.Report)
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read migration approval selector: %w", err) }
	var selector proofMigrationApproval
	if err := json.Unmarshal(body, &selector); err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot decode migration approval selector: %w", err) }
	if selector.Version != 1 || selector.BindingHash != d.BindingHash || selector.Session == "" || selector.Invocation == "" {
		return domain.NativeAudit{}, errors.New("migration approval selector lacks the current source binding")
	}
	if d.Run.NativeHarness() != domain.HarnessOpenCode {
		return domain.NativeAudit{}, errors.New("this native form requires OpenCode; use the service's answered owner ask in other harnesses")
	}
	control, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(d.Run.WorktreeBase)), ".workspace", "autopilot", "control-session"))
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot bind the real migration control room: %w", err) }
	if strings.TrimSpace(string(control)) != selector.Session { return domain.NativeAudit{}, errors.New("approval belongs to another control room") }
	path, err := a.openCodeStorePath()
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot resolve native approval store: %w", err) }
	store, err := openOpenCodeStore(ctx, path)
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot snapshot native approval: %w", err) }
	defer func() {
		if err := store.close(); err != nil { log.Error().Ctx(ctx).Err(err).Msgf("cannot close native migration approval snapshot") }
	}()
	session, err := store.session(ctx, selector.Session)
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native approval session: %w", err) }
	if session.Parent != "" || session.Archived != 0 || realPath(session.Directory) != realPath(filepath.Dir(filepath.Dir(d.Run.WorktreeBase))) {
		return domain.NativeAudit{}, errors.New("migration approval must come from the live primary control room")
	}
	calls, err := store.missionCalls(ctx, session.ID, "question", auditPartLimit)
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native owner forms: %w", err) }
	var matches []domain.NativeAudit
	for _, call := range calls {
		if call.ID != selector.Invocation || call.Status != "completed" || call.Created <= 0 || call.Completed < call.Created { continue }
		producer, err := store.message(ctx, session.ID, call.Message)
		if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot authenticate approval producer: %w", err) }
		if producer.Type != "assistant" || producer.Agent != session.Agent || producer.Finish != "tool-calls" ||
			producer.failed() || producer.Time.Completed < call.Completed || producer.Created > call.Stored || call.Stored > call.Created { continue }
		var input struct { Questions []struct { Question string `json:"question"`; Options []struct { Label string `json:"label"` } `json:"options"` } `json:"questions"` }
		if json.Unmarshal(call.Input["questions"], &input.Questions) != nil || len(input.Questions) != 1 ||
			input.Questions[0].Question != ProofMigrationQuestion(d.Run.IssueKey) { continue }
		option := false
		for _, candidate := range input.Questions[0].Options { option = option || candidate.Label == "Allow audited migration" }
		if !option { continue }
		var native struct {
			State struct {
				Metadata struct { Answers [][]string `json:"answers"`; Truncated bool `json:"truncated"` } `json:"metadata"`
				Content []struct { Type string `json:"type"`; Text string `json:"text"` } `json:"content"`
			} `json:"state"`
		}
		if err := json.Unmarshal([]byte(call.raw), &native); err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot decode native approval result: %w", err) }
		answers := native.State.Metadata.Answers
		if native.State.Metadata.Truncated || len(answers) != 1 || len(answers[0]) != 1 || answers[0][0] != "Allow audited migration" { continue }
		expected := fmt.Sprintf("User has answered your questions: %q=%q. You can now continue with the user's answers in mind.", input.Questions[0].Question, answers[0][0])
		if len(native.State.Content) != 1 || native.State.Content[0].Type != "text" || native.State.Content[0].Text != expected { continue }
		evidence := fmt.Sprintf("%s\n%s\n%s", string(body), producer.raw, call.raw)
		for _, id := range selector.UserMessages {
			message, err := store.message(ctx, session.ID, id)
			if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot authenticate owner follow-up: %w", err) }
			if message.Type != "user" || message.failed() || message.Created < call.Completed { return domain.NativeAudit{}, errors.New("migration owner follow-up is not a later native user message") }
			evidence = fmt.Sprintf("%s\n%s", evidence, message.raw)
		}
		matches = append(matches, domain.NativeAudit{Harness: domain.HarnessOpenCode, Coordinator: session.ID, Invocation: call.ID,
			Completion: call.Message, Report: d.Report, ReportHash: fmt.Sprintf("%x", sha256.Sum256(body)), StartedAt: call.Created, CompletedAt: call.Completed,
			Evidence: evidence, EvidenceHash: fmt.Sprintf("%x", sha256.Sum256([]byte(evidence)))})
	}
	if len(matches) != 1 { return domain.NativeAudit{}, errors.New("missing or ambiguous genuine native owner approval") }
	return matches[0], nil
}

func nativeAuditMarker(d nativeAuditData, hash string) string {
	if d.marker != "" { return fmt.Sprintf("%s %s", d.marker, hash) }
	return fmt.Sprintf("fixture-audit equivalent %s", hash)
}
