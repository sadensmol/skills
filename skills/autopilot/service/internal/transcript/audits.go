package transcript

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

const auditLimit = 16 << 20

const claudeAuditCompletionNote = "A task-notification fires each time this agent stops with no live background children of its own. The user can send it another message and resume it, so the same task-id may notify more than once."

type AuditData struct {
	After int64
	Run domain.Run
	Reports []string
}

func (a Activity) VerifyAudits(ctx context.Context, d AuditData) ([]domain.NativeAudit, error) {
	if len(d.Reports) != 2 || d.Reports[0] == d.Reports[1] {
		return nil, errors.New("two different native QA and reviewer audit reports are required")
	}
	var audits []domain.NativeAudit
	for i, role := range []string{"autopilot-qa", "autopilot-reviewer"} {
		body, err := auditBytes(d.Reports[i])
		if err != nil {
			return nil, err
		}
		var context struct { Kind string `json:"kind"` }
		if json.Unmarshal(body, &context) == nil && (context.Kind == "failure" || context.Kind == "carryover") {
			return nil, errors.New("ordinary-proof migration reports require VerifyProofMigrationAudits, never fixture equivalence")
		}
		audit, err := a.nativeAudit(ctx, nativeAuditData{run: d.Run, role: role, report: d.Reports[i], body: body, after: d.After})
		if err != nil {
			return nil, fmt.Errorf("cannot verify native %s audit: %w", role, err)
		}
		audits = append(audits, audit)
	}
	if audits[0].Child == audits[1].Child || audits[0].Coordinator != audits[1].Coordinator {
		return nil, errors.New("audits must come from distinct children of the same run coordinator")
	}
	return audits, nil
}

// nativeAudit verifies the audit in the transcripts of the run's own harness.
func (a Activity) nativeAudit(ctx context.Context, d nativeAuditData) (domain.NativeAudit, error) {
	switch d.run.NativeHarness() {
	case domain.HarnessAntigravity:
		return a.antigravityAudit(ctx, d)
	case domain.HarnessClaude:
		return a.claudeAudit(ctx, d)
	default:
		return a.openCodeAudit(ctx, d)
	}
}

func auditBytes(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("cannot inspect audit input: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > auditLimit {
		return nil, errors.New("audit input must be a bounded regular file")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != filepath.Clean(path) {
		return nil, errors.New("audit input must use its absolute physical path without symlinks")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open audit input: %w", err)
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, auditLimit+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read audit input: %w", err)
	}
	if len(body) > auditLimit {
		return nil, errors.New("audit input exceeds the size limit")
	}
	return body, nil
}

type nativeAuditData struct {
	marker string
	originalRole bool
	after int64
	outcome string
	repo string
	sha string
	run domain.Run
	role string
	report string
	body []byte
}

func (a Activity) openCodeAudit(ctx context.Context, d nativeAuditData) (audit domain.NativeAudit, err error) {
	path, err := a.openCodeStorePath()
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot resolve native data: %w", err) }
	store, err := openOpenCodeStore(ctx, path)
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot snapshot native tasks: %w", err) }
	defer func() { err = errors.Join(err, store.close()) }()
	sessions, err := store.runSessions(ctx, d.run.WorktreeBase)
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot identify native coordinator: %w", err) }
	var parents []openCodeStoreSession
	for _, session := range sessions { if session.Parent == "" && session.Archived == 0 { parents = append(parents, session) } }
	if len(parents) != 1 { return domain.NativeAudit{}, errors.New("native run coordinator is missing or ambiguous") }
	coordinator := parents[0]
	calls, err := store.missionCalls(ctx, coordinator.ID, "subagent", invocationLimit)
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native invocations: %w", err) }
	hash := fmt.Sprintf("%x", sha256.Sum256(d.body))
	marker := nativeAuditMarker(d, hash)
	if d.originalRole {
		originals := map[string]bool{}
		for _, call := range calls {
			role, valid := call.inputText("agent")
			target, readable := call.inputText("sessionID")
			if valid && readable && role == d.role && target == "" && call.Child != "" { originals[call.Child] = true }
		}
		if len(originals) != 1 { return domain.NativeAudit{}, errors.New("original migration role is missing or ambiguous") }
	}
	var verified []domain.NativeAudit
	for i, call := range calls {
		if role, ok := call.inputText("agent"); !ok || role != d.role { continue }
		child := call.Child
		if d.after > 0 && call.Created <= d.after { continue }
		if child == "" || call.Status != "completed" || call.Created <= 0 || call.Completed < call.Created { continue }
		if requested, ok := call.inputText("sessionID"); !ok || requested != "" && requested != child { continue }
		current := true
		for j, other := range calls {
			if j == i { continue }
			target, ok := other.inputText("sessionID")
			if !ok { return domain.NativeAudit{}, errors.New("native continuation target is unreadable") }
			if other.Child != child && target != child { continue }
			if other.Created <= 0 || other.Created >= call.Created { current = false; break }
		}
		if !current { continue }
		session, err := store.session(ctx, child)
		if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot bind native child: %w", err) }
		if session.Parent != coordinator.ID || session.Agent != d.role || realPath(session.Directory) != realPath(d.run.WorktreeBase) { continue }
		launches := 0
		var original openCodeCall
		for _, launch := range calls {
			if launch.Child != child { continue }
			role, ok := launch.inputText("agent")
			if !ok { return domain.NativeAudit{}, errors.New("native child has an unreadable invocation type") }
			if role != d.role { return domain.NativeAudit{}, errors.New("native child was invoked under different roles") }
			resume, ok := launch.inputText("sessionID")
			if !ok { return domain.NativeAudit{}, errors.New("invalid native continuation") }
			if resume != "" && resume != child { return domain.NativeAudit{}, errors.New("native continuation targets another child") }
			if resume == "" {
				if launch.Created <= 0 || launch.Created > call.Created { return domain.NativeAudit{}, errors.New("native original launch ancestry or timing mismatch") }
				launches++
				original = launch
			}
		}
		if launches != 1 { continue }
		// the first idle record after the call ends the child's turn for it; the last assistant message before it holds the verdict
		messages, err := store.messages(ctx, child, "", call.Created, messageLimit)
		if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native completion: %w", err) }
		idle, final := -1, -1
		for j, message := range messages {
			if message.Type == "idle" { idle = j; break }
			if message.Type == "assistant" { final = j }
		}
		if idle < 0 || final < 0 { continue }
		end, message := messages[idle], messages[final]
		if end.Outcome != "succeeded" || end.failed() { continue }
		if message.Agent != d.role || message.Finish != "stop" || message.Time.Completed == 0 || message.Time.Completed < call.Created || message.Time.Completed > end.Created || message.failed() { continue }
		tools, err := store.missionCalls(ctx, child, "", auditPartLimit)
		if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native audit writes: %w", err) }
		writeID, writeEvidence := "", ""
		for _, tool := range tools {
			start := tool.Created
			if start == 0 { start = tool.Stored }
			if start <= 0 { return domain.NativeAudit{}, errors.New("native audit tool has no mission timing") }
			if start < call.Created {
				if (tool.Status == "completed" || tool.Status == "error") && tool.Completed >= start && tool.Completed <= call.Created { continue }
				return domain.NativeAudit{}, errors.New("historical native tool overlaps the current audit mission")
			}
			if start > end.Created { return domain.NativeAudit{}, errors.New("native child has work after the selected completion") }
			if tool.Status != "completed" || tool.Completed < start || tool.Completed > message.Time.Completed { return domain.NativeAudit{}, errors.New("current native audit mission has unfinished or failed tools") }
			if target, matches := auditWrite(tool.Name, tool.Input, d); target {
				writeID = ""
				if matches && tool.Created > 0 && tool.Created >= call.Created { writeID, writeEvidence = tool.ID, tool.raw }
			}
		}
		texts, err := store.texts(ctx, child, message.ID)
		if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native verdict: %w", err) }
		// the verdict is the report OpenCode builds from the message: its non-empty text parts joined by a blank line
		var parts []string
		for _, text := range texts {
			if text.Created < call.Created || text.Created > message.Time.Completed { return domain.NativeAudit{}, errors.New("native verdict lies outside its audit mission") }
			if text.Text != "" { parts = append(parts, text.Text) }
		}
		verdict := strings.Join(parts, "\n\n")
		if writeID == "" || !nativeAuditVerdict(verdict, d, marker) { continue }
		notice, err := openCodeCompletion(ctx, openCodeCompletionData{store:store, coordinator:coordinator, original:original, call:call, end:end, verdict:verdict})
		if err != nil { return domain.NativeAudit{}, err }
		evidence := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s", original.raw, call.raw, message.raw, end.raw, writeEvidence, verdict, notice.launches, notice.evidence)
		verified = append(verified, domain.NativeAudit{EvidenceHash: fmt.Sprintf("%x", sha256.Sum256([]byte(evidence))), Harness: "opencode", Coordinator: coordinator.ID, Child: child, Invocation: call.ID, Write: writeID, Completion: notice.id, Report: d.report, ReportHash: hash, StartedAt: call.Created, CompletedAt: notice.created, Evidence: evidence})
	}
	if len(verified) != 1 { return domain.NativeAudit{}, errors.New("missing or ambiguous completed native role audit; asynchronous launch alone is not completion") }
	return verified[0], nil
}

type openCodeNotice struct {
	id string
	created int64
	launches string
	evidence string
}

type openCodeCompletionData struct {
	store openCodeStore
	coordinator openCodeStoreSession
	original openCodeCall
	call openCodeCall
	end openCodeStoreMessage
	verdict string
}

// openCodeCompletion binds the original launch and the current call to the coordinator's turns that made them, and
// finds the one subagent notice that delivered the child's verdict for the current call to the coordinator.
func openCodeCompletion(ctx context.Context, d openCodeCompletionData) (openCodeNotice, error) {
	description, ok := d.call.inputText("description")
	if !ok || strings.TrimSpace(description) == "" { return openCodeNotice{}, errors.New("native background invocation has no mission description") }
	var launches strings.Builder
	for _, call := range []openCodeCall{d.original, d.call} {
		message, err := d.store.message(ctx, d.coordinator.ID, call.Message)
		if err != nil { return openCodeNotice{}, fmt.Errorf("cannot bind native background launch producer: %w", err) }
		if message.Type != "assistant" || message.Agent != d.coordinator.Agent || message.Finish != "tool-calls" || message.Created <= 0 || message.Time.Created != message.Created || call.Stored < message.Created || call.Stored > call.Created || message.Time.Completed < call.Completed || message.failed() { return openCodeNotice{}, errors.New("native background launch lacks authenticated coordinator message boundaries") }
		fmt.Fprintf(&launches, "%s\n%s\n", message.ID, message.raw)
	}
	notices, err := d.store.messages(ctx, d.coordinator.ID, "synthetic", d.end.Created, noticeLimit)
	if err != nil { return openCodeNotice{}, fmt.Errorf("cannot read native background completion: %w", err) }
	head := fmt.Sprintf("<background-result kind=\"subagent\" sessionID=\"%s\" state=\"completed\" description=\"%s\">\n", d.call.Child, description)
	var matches []openCodeNotice
	for _, notice := range notices {
		if notice.Created <= d.call.Completed || notice.Time.Created != notice.Created || notice.Metadata.Source != "subagent" || notice.Metadata.ChildID != d.call.Child || notice.Metadata.State != "completed" || notice.Description != description { continue }
		body, opened := strings.CutPrefix(notice.Text, head)
		body, closed := strings.CutSuffix(body, "\n</background-result>")
		if !opened || !closed || strings.TrimSpace(body) != strings.TrimSpace(d.verdict) { continue }
		matches = append(matches, openCodeNotice{id:notice.ID, created:notice.Created, launches:launches.String(), evidence:fmt.Sprintf("%s\n%d\n%s", notice.ID, notice.Created, notice.raw)})
	}
	if len(matches) != 1 { return openCodeNotice{}, errors.New("missing or ambiguous native background completion for the current invocation") }
	return matches[0], nil
}

type claudeAuditBlock struct {
	Type string `json:"type"`
	ID string `json:"id"`
	Name string `json:"name"`
	Text string `json:"text"`
	ToolUseID string `json:"tool_use_id"`
	IsError bool `json:"is_error"`
	Input map[string]json.RawMessage `json:"input"`
}

type claudeAuditRecord struct {
	nativeEvidence []byte
	Timestamp time.Time `json:"timestamp"`
	ParentUUID string `json:"parentUuid"`
	SourceAssistantUUID string `json:"sourceToolAssistantUUID"`
	SourceToolUseID string `json:"sourceToolUseID"`
	IsMeta bool `json:"isMeta"`
	Type string `json:"type"`
	UUID string `json:"uuid"`
	SessionID string `json:"sessionId"`
	AgentID string `json:"agentId"`
	Sidechain bool `json:"isSidechain"`
	Origin struct { Kind string `json:"kind"`; Producer string `json:"producer"`; Failure json.RawMessage `json:"failure"` } `json:"origin"`
	Message struct { Content json.RawMessage `json:"content"`; StopReason string `json:"stop_reason"` } `json:"message"`
	Result json.RawMessage `json:"toolUseResult"`
}

func claudeAuditRecords(body []byte) ([]claudeAuditRecord, error) {
	var records []claudeAuditRecord
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), auditLimit)
	for scanner.Scan() {
		var record claudeAuditRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil { return nil, fmt.Errorf("cannot decode native transcript record: %w", err) }
		records = append(records, record)
	}
	if err := scanner.Err(); err != nil { return nil, fmt.Errorf("cannot scan native transcript: %w", err) }
	return records, nil
}

type claudeAuditResult struct {
	Status string `json:"status"`
	AgentID string `json:"agentId"`
	AgentType string `json:"agentType"`
	Content []claudeAuditBlock `json:"content"`
}

type claudeAuditInvocation struct {
	call claudeAuditBlock
	request claudeAuditRecord
	response claudeAuditRecord
	result claudeAuditResult
	role string
	target string
}

func claudeAuditInvocations(records []claudeAuditRecord, session string) ([]claudeAuditInvocation, error) {
	calls := map[string]claudeAuditInvocation{}
	for _, row := range records {
		if row.Type != "assistant" || row.Sidechain || row.SessionID != session { continue }
		var blocks []claudeAuditBlock
		if json.Unmarshal(row.Message.Content, &blocks) != nil { continue }
		for _, block := range blocks {
			if block.Type != "tool_use" || (block.Name != "Agent" && block.Name != "Task" && block.Name != "SendMessage") { continue }
			if block.ID == "" || row.UUID == "" { return nil, errors.New("native invocation identity is missing") }
			if _, duplicate := calls[block.ID]; duplicate { return nil, errors.New("ambiguous native invocation identity") }
			inv := claudeAuditInvocation{call:block, request:row}
			if raw := block.Input["subagent_type"]; len(raw) != 0 && json.Unmarshal(raw,&inv.role) != nil { return nil, errors.New("invalid native invocation role") }
			for _, key := range []string{"resume","task_id","to"} {
				if raw := block.Input[key]; len(raw) != 0 {
					var target string
					if json.Unmarshal(raw,&target) != nil || target == "" || inv.target != "" { return nil, errors.New("ambiguous or invalid native continuation target") }
					inv.target = target
				}
			}
			calls[block.ID] = inv
		}
	}
	var invocations []claudeAuditInvocation
	paired := map[string]bool{}
	for _, row := range records {
		if row.Type != "user" || row.Sidechain || row.SessionID != session { continue }
		var blocks []claudeAuditBlock
		if json.Unmarshal(row.Message.Content,&blocks) != nil { continue }
		var matches []claudeAuditBlock
		for _, block := range blocks { if block.Type == "tool_result" { if _,ok:=calls[block.ToolUseID];ok { matches=append(matches,block) } } }
		if len(matches) > 1 { return nil, errors.New("native result has ambiguous invocation mapping") }
		if len(matches) != 1 || matches[0].IsError { continue }
		inv := calls[matches[0].ToolUseID]
		if paired[inv.call.ID] { return nil, errors.New("ambiguous native invocation result") }
		paired[inv.call.ID] = true
		if row.UUID == "" || row.Timestamp.IsZero() || inv.request.Timestamp.IsZero() || row.Timestamp.Before(inv.request.Timestamp) {
			if inv.target != "" { inv.result.AgentID=inv.target; invocations=append(invocations,inv) }
			continue
		}
		if row.SourceAssistantUUID != "" && row.SourceAssistantUUID != inv.request.UUID { return nil, errors.New("native result assistant linkage mismatch") }
		inv.response = row
		if inv.call.Name == "SendMessage" {
			var reply struct { Success *bool `json:"success"` }
			if json.Unmarshal(row.Result,&reply) != nil || reply.Success != nil && !*reply.Success { continue }
			inv.result = claudeAuditResult{Status:"async_launched", AgentID:inv.target}
		} else {
			if json.Unmarshal(row.Result,&inv.result) != nil || (inv.result.Status != "completed" && inv.result.Status != "async_launched") { continue }
			if inv.target != "" && inv.result.AgentID != inv.target { return nil, errors.New("native continuation result names a different child") }
		}
		if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(inv.result.AgentID) { continue }
		invocations = append(invocations,inv)
	}
	for id,inv := range calls {
		if !paired[id] && inv.target != "" { inv.result.AgentID=inv.target;invocations=append(invocations,inv) }
	}
	return invocations,nil
}

type claudeAuditMissionData struct {
	child string
	session string
	start time.Time
	end time.Time
	marker string
	input nativeAuditData
}

func claudeAuditMission(records []claudeAuditRecord, d claudeAuditMissionData) (string, []byte, error) {
	pending := map[string]string{}
	writes, targets := map[string]bool{}, map[string]bool{}
	writeID, final, prompted := "", false, false
	var evidence []claudeAuditRecord
	previous := time.Time{}
	issued := map[string]time.Time{}
	for _, row := range records {
		if row.Type != "assistant" && row.Type != "user" { continue }
		if !row.Sidechain || row.AgentID != d.child || row.SessionID != d.session { return "",nil,errors.New("native child transcript ancestry mismatch") }
		if row.Timestamp.IsZero() || row.UUID == "" { return "",nil,errors.New("native child mission timing or identity is missing") }
		// claude code stamps the content a tool adds (a loaded skill) before it writes that tool's result
		if row.IsMeta && row.SourceToolUseID != "" {
			at, ok := issued[row.SourceToolUseID]
			if !ok || row.Timestamp.Before(at) { return "",nil,errors.New("native child mission chronology is ambiguous") }
		} else {
			if !previous.IsZero() && row.Timestamp.Before(previous) { return "",nil,errors.New("native child mission chronology is ambiguous") }
			previous = row.Timestamp
		}
		if row.Type == "assistant" {
			var calls []claudeAuditBlock
			if json.Unmarshal(row.Message.Content,&calls) == nil { for _, block := range calls { if block.Type == "tool_use" && block.ID != "" { issued[block.ID] = row.Timestamp } } }
		}
		if row.Timestamp.Before(d.start) { continue }
		if row.Timestamp.After(d.end) { return "",nil,errors.New("native child has work after the selected completion") }
		evidence = append(evidence,row)
		var content []claudeAuditBlock
		if json.Unmarshal(row.Message.Content,&content) != nil {
			var prompt string
			if row.Type == "user" && json.Unmarshal(row.Message.Content,&prompt) == nil && !row.IsMeta {
				if prompted { return "",nil,errors.New("multiple native audit mission inputs") }
				prompted,final = true,false
				continue
			}
			return "",nil,errors.New("native child content is unavailable")
		}
		if row.Type == "user" && !row.IsMeta {
			input := false
			for _, block := range content { if block.Type == "text" { input = true }; if block.Type == "tool_result" { input = false; break } }
			if input { if prompted { return "",nil,errors.New("multiple native audit mission inputs") }; prompted = true }
		}
		final = row.Type == "assistant" && row.Message.StopReason == "end_turn"
		var text strings.Builder
		for _, block := range content {
			if block.Type == "text" { text.WriteString(block.Text) }
			if row.Type == "assistant" && block.Type == "tool_use" {
				if !prompted || block.ID == "" || pending[block.ID] != "" { return "",nil,errors.New("native audit tool has no unique current mission input") }
				pending[block.ID] = row.UUID
				targets[block.ID],writes[block.ID] = auditWrite(block.Name,block.Input,d.input)
			}
			if row.Type == "user" && block.Type == "tool_result" {
				if block.IsError { return "",nil,errors.New("current native audit mission tool failed") }
				if pending[block.ToolUseID] == "" || row.SourceAssistantUUID != "" && row.SourceAssistantUUID != pending[block.ToolUseID] { return "",nil,errors.New("native audit tool result has no current mission linkage") }
				delete(pending,block.ToolUseID)
				if targets[block.ToolUseID] { writeID="";if writes[block.ToolUseID] { writeID=block.ToolUseID } }
			}
		}
		final = final && nativeAuditVerdict(text.String(),d.input,d.marker)
	}
	if !prompted || !final || len(pending) != 0 || writeID == "" { return "",nil,errors.New("current native audit mission lacks a completed report write and exact verdict") }
	body,err:=json.Marshal(evidence)
	if err != nil { return "",nil,fmt.Errorf("cannot bind native audit mission: %w",err) }
	return writeID,body,nil
}

func (a Activity) claudeAudit(ctx context.Context, d nativeAuditData) (domain.NativeAudit, error) {
	if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(d.run.AgentSession) { return domain.NativeAudit{}, errors.New("invalid native coordinator id") }
	projects, err := filepath.EvalSymlinks(a.ClaudeProjects)
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot resolve native projects folder: %w", err) }
	paths, err := filepath.Glob(filepath.Join(projects, "*", fmt.Sprintf("%s.jsonl", d.run.AgentSession)))
	if err != nil || len(paths) != 1 { return domain.NativeAudit{}, errors.New("native coordinator transcript is missing or ambiguous") }
	body, err := auditBytes(paths[0])
	if err != nil { return domain.NativeAudit{}, err }
	records, err := claudeAuditRecords(body)
	if err != nil { return domain.NativeAudit{}, err }
	invocations,err:=claudeAuditInvocations(records,d.run.AgentSession)
	if err != nil { return domain.NativeAudit{},err }
	originals:=map[string]claudeAuditInvocation{}
	latest:=map[string]claudeAuditInvocation{}
	for _,inv:=range invocations {
		child:=inv.result.AgentID
		if inv.target=="" && inv.call.Name!="SendMessage" {
			if inv.role=="" || inv.request.Timestamp.IsZero() || inv.response.Timestamp.IsZero() { continue }
			if _,exists:=originals[child];exists { return domain.NativeAudit{},errors.New("ambiguous native child original launch") }
			if inv.result.AgentType!="" && inv.result.AgentType!=inv.role { return domain.NativeAudit{},errors.New("native original launch role mismatch") }
			originals[child]=inv
		}
	}
	for _,inv:=range invocations {
		child:=inv.result.AgentID
		original,ok:=originals[child]
		if !ok { continue }
		if inv.role!="" && inv.role!=original.role || inv.result.AgentType!="" && inv.result.AgentType!=original.role { return domain.NativeAudit{},errors.New("native continuation retypes its original child role") }
		if inv.request.Timestamp.IsZero() || inv.response.Timestamp.IsZero() { return domain.NativeAudit{},errors.New("native current mission boundaries are missing") }
		if inv.call.ID!=original.call.ID && (inv.target!=child || inv.request.Timestamp.Before(original.response.Timestamp)) { return domain.NativeAudit{},errors.New("native continuation original launch or child linkage mismatch") }
		if old,exists:=latest[child];exists {
			if old.request.Timestamp.Equal(inv.request.Timestamp) { return domain.NativeAudit{},errors.New("ambiguous native current mission start") }
			if old.request.Timestamp.After(inv.request.Timestamp) { continue }
		}
		latest[child]=inv
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(d.body))
	marker := nativeAuditMarker(d, hash)
	if d.originalRole {
		count := 0
		for _, original := range originals { if original.role == d.role { count++ } }
		if count != 1 { return domain.NativeAudit{}, errors.New("original migration role is missing or ambiguous") }
	}
	type candidate struct { invocation claudeAuditInvocation; completion claudeAuditRecord }
	var candidates []candidate
	for child,inv:=range latest {
		if d.after > 0 && inv.request.Timestamp.UnixMilli() <= d.after { continue }
		if originals[child].role!=d.role || inv.result.Status!="completed" { continue }
		returned:=false
		for _,block:=range inv.result.Content { returned=returned || block.Type=="text" && nativeAuditVerdict(block.Text,d,marker) }
		if returned { candidates=append(candidates,candidate{invocation:inv,completion:inv.response}) }
	}
	for _, record := range records {
		if record.Type != "user" || record.UUID == "" || record.Sidechain || record.SessionID != d.run.AgentSession || record.Origin.Kind != "task-notification" || record.Origin.Producer != "session-task" { continue }
		if len(record.Origin.Failure) != 0 && string(record.Origin.Failure) != "null" { continue }
		var text string
		if json.Unmarshal(record.Message.Content, &text) != nil {
			var blocks []claudeAuditBlock
			if json.Unmarshal(record.Message.Content, &blocks) != nil { continue }
			var joined strings.Builder
			for _, block := range blocks { if block.Type == "text" { joined.WriteString(block.Text) } }
			text = joined.String()
		}
		for {
			start := strings.Index(text, "<task-notification>")
			if start < 0 { break }
			text = text[start:]
			end := strings.Index(text, "</task-notification>")
			if end < 0 { break }
			end += len("</task-notification>")
			var notice struct { TaskID string `xml:"task-id"`; ToolUseID string `xml:"tool-use-id"`; Status string `xml:"status"`; Result string `xml:"result"`; Note string `xml:"note"` }
			err := xml.Unmarshal([]byte(text[:end]), &notice)
			text = text[end:]
			if err != nil || notice.Status != "completed" || !nativeAuditVerdict(notice.Result, d, marker) { continue }
			if strings.TrimSpace(notice.Note) != claudeAuditCompletionNote { continue }
			inv,ok:=latest[notice.TaskID]
			if d.after > 0 && inv.request.Timestamp.UnixMilli() <= d.after { continue }
			original:=originals[notice.TaskID]
			if !ok || original.role!=d.role || (notice.ToolUseID!=inv.call.ID && notice.ToolUseID!=original.call.ID) { continue }
			if record.Timestamp.IsZero() || record.Timestamp.Before(inv.response.Timestamp) { return domain.NativeAudit{},errors.New("native completion notice has no current mission boundary") }
			candidates=append(candidates,candidate{invocation:inv,completion:record})
		}
	}
	var verified []domain.NativeAudit
	for _,selected:=range candidates {
		if ctx.Err() != nil { return domain.NativeAudit{}, fmt.Errorf("native audit cancelled: %w", ctx.Err()) }
		inv:=selected.invocation
		child:=inv.result.AgentID
		childBody, err := auditBytes(filepath.Join(filepath.Dir(paths[0]), d.run.AgentSession, "subagents", fmt.Sprintf("agent-%s.jsonl", child)))
		if err != nil { return domain.NativeAudit{}, err }
		childRecords, err := claudeAuditRecords(childBody)
		if err != nil { return domain.NativeAudit{}, err }
		writeID,mission,err:=claudeAuditMission(childRecords,claudeAuditMissionData{child:child,session:d.run.AgentSession,start:inv.request.Timestamp,end:selected.completion.Timestamp,marker:marker,input:d})
		if err != nil { return domain.NativeAudit{},err }
		original:=originals[child]
		evidence,err:=json.Marshal([]any{original.request,original.response,inv.request,selected.completion,json.RawMessage(mission)})
		if err != nil { return domain.NativeAudit{},fmt.Errorf("cannot bind native continuation evidence: %w",err) }
		audit := domain.NativeAudit{EvidenceHash:fmt.Sprintf("%x",sha256.Sum256(evidence)),Harness:"claude",Coordinator:d.run.AgentSession,Child:child,Invocation:inv.call.ID,Write:writeID,Completion:selected.completion.UUID,Report:d.report,ReportHash:hash}
		if d.outcome != "" || d.after > 0 { audit.StartedAt, audit.CompletedAt, audit.Evidence = inv.request.Timestamp.UnixMilli(), selected.completion.Timestamp.UnixMilli(), string(evidence) }
		verified=append(verified,audit)
	}
	if len(verified) != 1 { return domain.NativeAudit{}, errors.New("missing or ambiguous completed native role audit; asynchronous launch alone is not completion") }
	return verified[0], nil
}

func auditVerdict(text, marker string) bool {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), ">") {
			continue
		}
		return strings.TrimSpace(strings.Join(lines[i:], "\n")) == marker
	}
	return false
}

func auditWrite(tool string, input map[string]json.RawMessage, d nativeAuditData) (bool, bool) {
	var path, content string
	switch tool {
	case "write", "Write":
		key := "path"
		if tool == "Write" { key = "file_path" }
		if json.Unmarshal(input[key], &path) != nil || json.Unmarshal(input["content"], &content) != nil { return false, false }
	case "patch":
		var patch string
		if json.Unmarshal(input["patchText"], &patch) != nil { return false, false }
		return auditPatch(patch, d)
	default:
		return false, false
	}
	return auditPath(path, d) == d.report, content == string(d.body)
}

func auditPath(path string, d nativeAuditData) string {
	if !filepath.IsAbs(path) { path = filepath.Join(d.run.WorktreeBase, path) }
	return realPath(filepath.Clean(path))
}

// auditPatch reads an OpenCode patch as its parser does: it targets the report when any of its file headers names the
// report, and it writes the report only as one Add File hunk of the report whose + lines are the report.
func auditPatch(patch string, d nativeAuditData) (bool, bool) {
	lines := strings.Split(strings.TrimSpace(patch), "\n")
	for i, line := range lines { lines[i] = strings.TrimSuffix(line, "\r") }
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "*** Begin Patch" || strings.TrimSpace(lines[len(lines)-1]) != "*** End Patch" { return false, false }
	body := lines[1:len(lines)-1]
	target := slices.ContainsFunc(patchFiles(strings.Join(body, "\n")), func(file string) bool { return auditPath(file, d) == d.report })
	name, ok := strings.CutPrefix(strings.TrimSpace(body[0]), "*** Add File: ")
	if !ok || len(body) < 2 || auditPath(strings.TrimSpace(name), d) != d.report { return target, false }
	var content strings.Builder
	for _, line := range body[1:] {
		text, ok := strings.CutPrefix(line, "+")
		if !ok { return target, false }
		content.WriteString(text)
		content.WriteByte('\n')
	}
	return target, content.String() == string(d.body)
}
