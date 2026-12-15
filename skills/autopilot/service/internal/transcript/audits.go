package transcript

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
		var audit domain.NativeAudit
		if d.Run.AgentSession != "" {
			audit, err = a.claudeAudit(ctx, nativeAuditData{run: d.Run, role: role, report: d.Reports[i], body: body, after:d.After})
		} else {
			audit, err = a.openCodeAudit(ctx, nativeAuditData{run: d.Run, role: role, report: d.Reports[i], body: body, after:d.After})
		}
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
	after int64
	outcome string
	repo string
	sha string
	run domain.Run
	role string
	report string
	body []byte
}

type nativePart struct {
	raw string
	ID string `json:"id"`
	Type string `json:"type"`
	Tool string `json:"tool"`
	Text string `json:"text"`
	State struct {
		Status string `json:"status"`
		Input map[string]json.RawMessage `json:"input"`
		Output string `json:"output"`
		Metadata struct {
			SessionID string `json:"sessionId"`
			ParentID string `json:"parentSessionId"`
			Background bool `json:"background"`
			JobID string `json:"jobId"`
		} `json:"metadata"`
		Time struct { Start int64 `json:"start"`; End int64 `json:"end"` } `json:"time"`
	} `json:"state"`
}

func (a Activity) openCodeAudit(ctx context.Context, d nativeAuditData) (domain.NativeAudit, error) {
	path := a.OpenCodeDB
	if path == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			home, err := os.UserHomeDir()
			if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot resolve native data: %w", err) }
			data = filepath.Join(home, ".local", "share")
		}
		path = filepath.Join(data, "opencode", "opencode.db")
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(1000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot open native task store: %w", err) }
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot snapshot native tasks: %w", err) }
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `select id from session where directory in (?, ?) and parent_id is null and time_archived is null order by time_created, id limit 2`, d.run.WorktreeBase, realPath(d.run.WorktreeBase))
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot identify native coordinator: %w", err) }
	var parents []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil { rows.Close(); return domain.NativeAudit{}, fmt.Errorf("cannot read native coordinator: %w", err) }
		parents = append(parents, id)
	}
	if err := rows.Err(); err != nil { rows.Close(); return domain.NativeAudit{}, fmt.Errorf("cannot list native coordinators: %w", err) }
	rows.Close()
	if len(parents) != 1 { return domain.NativeAudit{}, errors.New("native run coordinator is missing or ambiguous") }
	rows, err = tx.QueryContext(ctx, `select id, data from part where session_id = ? and json_extract(data, '$.tool') = 'task' order by time_created, id limit 10001`, parents[0])
	if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native invocations: %w", err) }
	var calls []nativePart
	invocationBytes := 0
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil { rows.Close(); return domain.NativeAudit{}, fmt.Errorf("cannot read native invocation: %w", err) }
		invocationBytes += len(raw)
		if invocationBytes > auditLimit { rows.Close(); return domain.NativeAudit{}, errors.New("native invocation data exceeds limit") }
		var part nativePart
		if err := json.Unmarshal([]byte(raw), &part); err != nil { rows.Close(); return domain.NativeAudit{}, fmt.Errorf("cannot decode native invocation: %w", err) }
		part.ID = id
		part.raw = raw
		calls = append(calls, part)
	}
	if err := rows.Err(); err != nil { rows.Close(); return domain.NativeAudit{}, fmt.Errorf("cannot list native invocations: %w", err) }
	rows.Close()
	if len(calls) > 10000 { return domain.NativeAudit{}, errors.New("native invocation limit exceeded") }
	hash := fmt.Sprintf("%x", sha256.Sum256(d.body))
	marker := fmt.Sprintf("fixture-audit equivalent %s", hash)
	var verified []domain.NativeAudit
	for _, call := range calls {
		var role string
		if err := json.Unmarshal(call.State.Input["subagent_type"], &role); err != nil || role != d.role { continue }
		child := call.State.Metadata.SessionID
		if d.after > 0 && call.State.Time.Start <= d.after { continue }
		if child == "" || call.State.Metadata.ParentID != parents[0] || call.State.Status != "completed" || call.State.Time.Start <= 0 || call.State.Time.End < call.State.Time.Start { continue }
		var requested string
		if raw := call.State.Input["task_id"]; len(raw) != 0 {
			if json.Unmarshal(raw, &requested) != nil || requested != child { continue }
		}
		background := false
		if raw := call.State.Input["background"]; len(raw) != 0 && json.Unmarshal(raw, &background) != nil { continue }
		current := true
		for _, other := range calls {
			if other.ID == call.ID { continue }
			var target string
			if raw := other.State.Input["task_id"]; len(raw) != 0 && json.Unmarshal(raw, &target) != nil { return domain.NativeAudit{}, errors.New("native continuation target is unreadable") }
			if other.State.Metadata.SessionID != child && target != child { continue }
			if other.State.Time.Start <= 0 || other.State.Time.Start >= call.State.Time.Start { current = false; break }
		}
		if !current { continue }
		if background {
			if !call.State.Metadata.Background || call.State.Metadata.JobID != child || !strings.HasPrefix(call.State.Output, fmt.Sprintf(`<task id="%s" state="running">`, child)) { continue }
		} else if !strings.Contains(call.State.Output, fmt.Sprintf(`<task id="%s" state="completed">`, child)) { continue }
		if !background && d.outcome == "" && !strings.Contains(call.State.Output, marker) { continue }
		if !background && d.outcome != "" {
			_, result, ok := strings.Cut(call.State.Output, "<task_result>")
			if !ok { continue }
			result, _, ok = strings.Cut(result, "</task_result>")
			if !ok || !nativeAuditVerdict(result, d, marker) { continue }
		}
		var parent, agent, directory string
		if err := tx.QueryRowContext(ctx, `select parent_id, agent, directory from session where id = ?`, child).Scan(&parent, &agent, &directory); err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot bind native child: %w", err) }
		if parent != parents[0] || agent != role || realPath(directory) != realPath(d.run.WorktreeBase) { continue }
		launches, originalEvidence := 0, ""
		var originalCall nativePart
		for _, original := range calls {
			if original.State.Metadata.SessionID != child { continue }
			var originalRole, resume string
			if err := json.Unmarshal(original.State.Input["subagent_type"], &originalRole); err != nil { return domain.NativeAudit{}, errors.New("native child has an unreadable invocation type") }
			if originalRole != role { return domain.NativeAudit{}, errors.New("native child was invoked under different roles") }
			if raw := original.State.Input["task_id"]; len(raw) != 0 {
				if err := json.Unmarshal(raw, &resume); err != nil { return domain.NativeAudit{}, errors.New("invalid native continuation") }
			}
			if resume != "" && resume != child { return domain.NativeAudit{}, errors.New("native continuation targets another child") }
			if resume == "" {
				if original.State.Metadata.ParentID != parents[0] || original.State.Time.Start <= 0 || original.State.Time.Start > call.State.Time.Start { return domain.NativeAudit{}, errors.New("native original launch ancestry or timing mismatch") }
				launches++
				originalEvidence = original.raw
				originalCall = original
			}
		}
		if launches != 1 { continue }
		var messageID, messageRaw string
		if err := tx.QueryRowContext(ctx, `select id, data from message where session_id = ? order by time_created desc, id desc limit 1`, child).Scan(&messageID, &messageRaw); err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native completion: %w", err) }
		var message struct { Role string `json:"role"`; Agent string `json:"agent"`; Finish string `json:"finish"`; Error json.RawMessage `json:"error"`; Time struct { Completed int64 `json:"completed"` } `json:"time"` }
		if err := json.Unmarshal([]byte(messageRaw), &message); err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot decode native completion: %w", err) }
		if message.Role != "assistant" || message.Agent != role || message.Finish != "stop" || message.Time.Completed == 0 || message.Time.Completed < call.State.Time.Start || !background && message.Time.Completed > call.State.Time.End || len(message.Error) > 0 && string(message.Error) != "null" { continue }
		parts, err := tx.QueryContext(ctx, `select id, message_id, time_created, data from part where session_id = ? order by time_created, id limit 10001`, child)
		if err != nil { return domain.NativeAudit{}, fmt.Errorf("cannot read native audit writes: %w", err) }
		writeID, writeEvidence := "", ""
		var finalText strings.Builder
		count := 0
		partBytes := 0
		for parts.Next() {
			var id, mid, raw string
			var created int64
			if err := parts.Scan(&id, &mid, &created, &raw); err != nil { parts.Close(); return domain.NativeAudit{}, fmt.Errorf("cannot read native audit part: %w", err) }
			count++
			partBytes += len(raw)
			if partBytes > auditLimit { parts.Close(); return domain.NativeAudit{}, errors.New("native audit data exceeds limit") }
			var part nativePart
			if err := json.Unmarshal([]byte(raw), &part); err != nil { parts.Close(); return domain.NativeAudit{}, fmt.Errorf("cannot decode native audit part: %w", err) }
			if part.Type == "tool" {
				start := part.State.Time.Start
				if start == 0 { start = created }
				if start <= 0 { parts.Close(); return domain.NativeAudit{}, errors.New("native audit tool has no mission timing") }
				if start < call.State.Time.Start {
					if (part.State.Status == "completed" || part.State.Status == "error") && part.State.Time.End >= start && part.State.Time.End <= call.State.Time.Start { continue }
					parts.Close(); return domain.NativeAudit{}, errors.New("historical native tool overlaps the current audit mission")
				}
				if part.State.Status != "completed" || part.State.Time.End < start || part.State.Time.End > message.Time.Completed { parts.Close(); return domain.NativeAudit{}, errors.New("current native audit mission has unfinished or failed tools") }
			}
			if target, matches := auditWrite(part.Tool, part.State.Input, d); target {
				writeID = ""
				if matches && part.State.Status == "completed" && part.State.Time.Start > 0 && part.State.Time.End >= part.State.Time.Start && part.State.Time.Start >= call.State.Time.Start && part.State.Time.End <= message.Time.Completed { writeID, writeEvidence = id, raw }
			}
			if mid == messageID && part.Type == "text" {
				if created < call.State.Time.Start || created > message.Time.Completed { parts.Close(); return domain.NativeAudit{}, errors.New("native verdict lies outside its audit mission") }
				finalText.WriteString(part.Text)
			}
		}
		if err := parts.Err(); err != nil { parts.Close(); return domain.NativeAudit{}, fmt.Errorf("cannot list native audit parts: %w", err) }
		parts.Close()
		if count > 10000 { return domain.NativeAudit{}, errors.New("native audit part limit exceeded") }
		if writeID != "" && nativeAuditVerdict(finalText.String(), d, marker) {
			evidence := fmt.Sprintf("%s\n%s\n%s\n%s\n%s", originalEvidence, call.raw, messageRaw, writeEvidence, finalText.String())
			completion, completed := messageID, message.Time.Completed
			if background {
				notice, err := openCodeBackgroundCompletion(ctx, openCodeBackgroundData{tx:tx, parent:parent, child:child, original:originalCall, call:call, completed:completed, final:finalText.String()})
				if err != nil { return domain.NativeAudit{}, err }
				completion, completed = notice.id, notice.created
				evidence = fmt.Sprintf("%s\n%s", evidence, notice.evidence)
			}
			audit := domain.NativeAudit{EvidenceHash: fmt.Sprintf("%x", sha256.Sum256([]byte(evidence))), Harness: "opencode", Coordinator: parent, Child: child, Invocation: call.ID, Write: writeID, Completion: completion, Report: d.report, ReportHash: hash}
			if d.outcome != "" || d.after > 0 || background { audit.StartedAt, audit.CompletedAt, audit.Evidence = call.State.Time.Start, completed, evidence }
			verified = append(verified, audit)
		}
	}
	if len(verified) != 1 { return domain.NativeAudit{}, errors.New("missing or ambiguous completed native role audit; asynchronous launch alone is not completion") }
	return verified[0], nil
}

type openCodeCompletion struct {
	id string
	created int64
	evidence string
}

type openCodeBackgroundData struct {
	tx *sql.Tx
	parent string
	child string
	original nativePart
	call nativePart
	completed int64
	final string
}

func openCodeBackgroundCompletion(ctx context.Context, d openCodeBackgroundData) (openCodeCompletion, error) {
	var description string
	if json.Unmarshal(d.call.State.Input["description"], &description) != nil || strings.TrimSpace(description) == "" { return openCodeCompletion{}, errors.New("native background invocation has no mission description") }
	var launches strings.Builder
	for _, call := range []nativePart{d.original,d.call} {
		var messageID, raw, agent string
		var partCreated, messageCreated int64
		err := d.tx.QueryRowContext(ctx, `select p.message_id,p.time_created,m.time_created,m.data,s.agent from part p join message m on m.id=p.message_id and m.session_id=p.session_id join session s on s.id=p.session_id where p.id=? and p.session_id=?`, call.ID,d.parent).Scan(&messageID,&partCreated,&messageCreated,&raw,&agent)
		if err != nil { return openCodeCompletion{}, fmt.Errorf("cannot bind native background launch producer: %w", err) }
		var message struct { Role string `json:"role"`; Agent string `json:"agent"`; Finish string `json:"finish"`; Error json.RawMessage `json:"error"`; Time struct { Created int64 `json:"created"`; Completed int64 `json:"completed"` } `json:"time"` }
		if len(raw)>auditLimit || json.Unmarshal([]byte(raw),&message)!=nil { return openCodeCompletion{}, errors.New("native background launch message is unavailable") }
		if messageID=="" || message.Role!="assistant" || message.Agent!=agent || message.Finish!="tool-calls" || messageCreated<=0 || message.Time.Created!=messageCreated || partCreated<messageCreated || partCreated>call.State.Time.Start || message.Time.Completed<call.State.Time.End || len(message.Error)>0 && string(message.Error)!="null" { return openCodeCompletion{}, errors.New("native background launch lacks authenticated coordinator message boundaries") }
		fmt.Fprintf(&launches,"%s\n%s\n",messageID,raw)
	}
	rows, err := d.tx.QueryContext(ctx, `select p.id,p.time_created,p.data,m.id,m.time_created,m.data,s.agent from part p join message m on m.id=p.message_id and m.session_id=p.session_id join session s on s.id=p.session_id where p.session_id=? and json_extract(p.data,'$.type')='text' and json_extract(p.data,'$.synthetic')=1 and p.time_created>=? order by p.time_created,p.id limit 1001`, d.parent,d.completed)
	if err != nil { return openCodeCompletion{}, fmt.Errorf("cannot read native background completion: %w",err) }
	defer rows.Close()
	var matches []openCodeCompletion
	count, size := 0,0
	for rows.Next() {
		var id, raw, messageID, messageRaw, agent string
		var created, messageCreated int64
		if err := rows.Scan(&id,&created,&raw,&messageID,&messageCreated,&messageRaw,&agent); err != nil { return openCodeCompletion{}, fmt.Errorf("cannot read native background notice: %w",err) }
		count++
		size += len(raw)+len(messageRaw)
		if count>1000 || size>auditLimit { return openCodeCompletion{}, errors.New("native background completion data exceeds limit") }
		var part struct { Type string `json:"type"`; Synthetic bool `json:"synthetic"`; Ignored bool `json:"ignored"`; Text string `json:"text"` }
		var message struct { Role string `json:"role"`; Agent string `json:"agent"`; Time struct { Created int64 `json:"created"` } `json:"time"` }
		if json.Unmarshal([]byte(raw),&part)!=nil || json.Unmarshal([]byte(messageRaw),&message)!=nil { return openCodeCompletion{}, errors.New("native background notice metadata is unreadable") }
		if id=="" || messageID=="" || part.Type!="text" || !part.Synthetic || part.Ignored || message.Role!="user" || message.Agent!=agent || message.Time.Created!=messageCreated || messageCreated<d.completed || messageCreated<=d.call.State.Time.End || created<messageCreated { continue }
		expected := fmt.Sprintf("<task id=\"%s\" state=\"completed\">\n<summary>Background task completed: %s</summary>\n<task_result>\n%s\n</task_result>\n</task>",d.child,description,strings.TrimSpace(d.final))
		if strings.TrimSpace(part.Text)!=expected { continue }
		matches=append(matches,openCodeCompletion{id:id,created:created,evidence:fmt.Sprintf("%s\n%s\n%s\n%s\n%d\n%s",launches.String(),id,messageID,raw,created,messageRaw)})
	}
	if err := rows.Err(); err != nil { return openCodeCompletion{}, fmt.Errorf("cannot list native background completions: %w",err) }
	if len(matches)!=1 { return openCodeCompletion{}, errors.New("missing or ambiguous native background completion for the current invocation") }
	return matches[0],nil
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
	for _, row := range records {
		if row.Type != "assistant" && row.Type != "user" { continue }
		if !row.Sidechain || row.AgentID != d.child || row.SessionID != d.session { return "",nil,errors.New("native child transcript ancestry mismatch") }
		if row.Timestamp.IsZero() || row.UUID == "" { return "",nil,errors.New("native child mission timing or identity is missing") }
		if !previous.IsZero() && row.Timestamp.Before(previous) { return "",nil,errors.New("native child mission chronology is ambiguous") }
		previous = row.Timestamp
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
	paths, err := filepath.Glob(filepath.Join(a.ClaudeProjects, "*", fmt.Sprintf("%s.jsonl", d.run.AgentSession)))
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
	marker := fmt.Sprintf("fixture-audit equivalent %s", hash)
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
		key := "filePath"
		if tool == "Write" { key = "file_path" }
		if json.Unmarshal(input[key], &path) != nil || json.Unmarshal(input["content"], &content) != nil { return false, false }
	case "apply_patch":
		var patch string
		if json.Unmarshal(input["patchText"], &patch) != nil { return false, false }
		lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
		if len(lines) < 4 || lines[0] != "*** Begin Patch" || lines[len(lines)-1] != "*** End Patch" { return false, false }
		var ok bool
		path, ok = strings.CutPrefix(lines[1], "*** Add File: ")
		if !ok { return false, false }
		var out strings.Builder
		for _, line := range lines[2:len(lines)-1] {
			text, ok := strings.CutPrefix(line, "+")
			if !ok { return false, false }
			out.WriteString(text)
			out.WriteByte('\n')
		}
		content = out.String()
	default:
		return false, false
	}
	if !filepath.IsAbs(path) { path = filepath.Join(d.run.WorktreeBase, path) }
	return realPath(filepath.Clean(path)) == d.report, content == string(d.body)
}
