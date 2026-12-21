package transcript

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	_ "modernc.org/sqlite"
)

// storeLimit bounds the rows and the bytes one audit query reads; a query that reads more fails with its own error.
type storeLimit struct {
	rows     int
	overflow string
	oversize string
}

var (
	invocationLimit = storeLimit{rows: 10000, overflow: "native invocation limit exceeded", oversize: "native invocation data exceeds limit"}
	auditPartLimit  = storeLimit{rows: 10000, overflow: "native audit part limit exceeded", oversize: "native audit data exceeds limit"}
	messageLimit    = storeLimit{rows: 10000, overflow: "native message limit exceeded", oversize: "native message data exceeds limit"}
	noticeLimit     = storeLimit{rows: 1000, overflow: "native background completion data exceeds limit", oversize: "native background completion data exceeds limit"}
	verdictLimit    = storeLimit{rows: 10000, overflow: "native verdict part limit exceeded", oversize: "native verdict data exceeds limit"}
)

// openCodeStore reads the OpenCode 2 session tables (session_v2, session_message, session_part) in one read-only
// snapshot. Migrated task calls also require their retained OpenCode 1 part rows in that same snapshot.
type openCodeStore struct {
	db *sql.DB
	tx *sql.Tx
}

type openCodeStoreSession struct {
	ID        string
	Parent    string
	Directory string
	Agent     string
	Created   int64
	Archived  int64
}

// openCodeCall is one indexed tool call or a corroborated migrated task call.
type openCodeCall struct {
	raw     string
	ID      string
	Session string
	Message string
	// Stored is the time the part row was written; Created and Completed are the call's own times.
	Stored    int64
	Updated   int64
	Name      string
	Status    string
	Input     map[string]json.RawMessage
	Child     string
	Created   int64
	Completed int64
}

type openCodeStoreMessage struct {
	raw         string
	ID          string          `json:"-"`
	Type        string          `json:"-"`
	Created     int64           `json:"-"`
	Agent       string          `json:"agent"`
	Finish      string          `json:"finish"`
	Outcome     string          `json:"outcome"`
	Error       json.RawMessage `json:"error"`
	Text        string          `json:"text"`
	Description string          `json:"description"`
	Time        struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
	Metadata struct {
		Source  string `json:"source"`
		ChildID string `json:"childID"`
		State   string `json:"state"`
	} `json:"metadata"`
}

type openCodeText struct {
	Created int64
	Text    string
}

func (m openCodeStoreMessage) failed() bool {
	return len(m.Error) > 0 && string(m.Error) != "null"
}

// inputText is a string input of the call: empty when it is absent, false when it is not a string.
func (c openCodeCall) inputText(key string) (string, bool) {
	raw, ok := c.Input[key]
	if !ok {
		return "", true
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

func (a Activity) openCodeStorePath() (string, error) {
	if a.OpenCodeDB != "" {
		return a.OpenCodeDB, nil
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot find the OpenCode data folder: %w", err)
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "opencode", "opencode.db"), nil
}

func openOpenCodeStore(ctx context.Context, path string) (openCodeStore, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(1000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return openCodeStore{}, fmt.Errorf("cannot open the OpenCode session store: %w", err)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		closeErr := db.Close()
		if closeErr != nil {
			return openCodeStore{}, fmt.Errorf("cannot close the OpenCode session store: %w", closeErr)
		}
		return openCodeStore{}, fmt.Errorf("cannot snapshot the OpenCode session store: %w", err)
	}
	return openCodeStore{db: db, tx: tx}, nil
}

func (s openCodeStore) close() error {
	if err := s.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return fmt.Errorf("cannot end the OpenCode store snapshot: %w", err)
	}
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("cannot close the OpenCode session store: %w", err)
	}
	return nil
}

// runSessions are the sessions whose folder is dir, by its given or its physical path.
func (s openCodeStore) runSessions(ctx context.Context, dir string) ([]openCodeStoreSession, error) {
	rows, err := s.tx.QueryContext(ctx, `select id, coalesce(parent_id, ''), directory, coalesce(agent, ''), time_created,
		coalesce(time_archived, 0) from session_v2 where directory in (?, ?) order by time_created, id`, dir, realPath(dir))
	if err != nil {
		return nil, fmt.Errorf("cannot query the OpenCode sessions: %w", err)
	}
	defer rows.Close()
	var sessions []openCodeStoreSession
	for rows.Next() {
		var session openCodeStoreSession
		if err := rows.Scan(&session.ID, &session.Parent, &session.Directory, &session.Agent, &session.Created, &session.Archived); err != nil {
			return nil, fmt.Errorf("cannot read an OpenCode session: %w", err)
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list the OpenCode sessions: %w", err)
	}
	return sessions, nil
}

func (s openCodeStore) session(ctx context.Context, id string) (openCodeStoreSession, error) {
	session := openCodeStoreSession{ID: id}
	err := s.tx.QueryRowContext(ctx, `select coalesce(parent_id, ''), directory, coalesce(agent, ''), time_created,
		coalesce(time_archived, 0) from session_v2 where id = ?`, id).
		Scan(&session.Parent, &session.Directory, &session.Agent, &session.Created, &session.Archived)
	if err != nil {
		return openCodeStoreSession{}, fmt.Errorf("cannot read OpenCode session %s: %w", id, err)
	}
	return session, nil
}

const openCodeCallColumns = `session_id, message_id, coalesce(call_id, ''), time_created, time_updated,
	coalesce(json_extract(data, '$.name'), ''), coalesce(json_extract(data, '$.state.status'), ''),
	coalesce(json_extract(data, '$.state.input'), '{}'), coalesce(json_extract(data, '$.state.metadata.sessionID'), ''),
	coalesce(json_extract(data, '$.time.created'), 0), coalesce(json_extract(data, '$.time.completed'), 0)`

// workCalls are every tool call of the sessions, with no row limit and without the stored call data: the progress
// check reads only the call's metadata.
func (s openCodeStore) workCalls(ctx context.Context, sessions []string) ([]openCodeCall, error) {
	if len(sessions) == 0 {
		return nil, nil
	}
	args := make([]any, len(sessions))
	for i, session := range sessions {
		args[i] = session
	}
	rows, err := s.tx.QueryContext(ctx, fmt.Sprintf(`select %s from session_part where type = 'tool' and session_id in (%s)
		order by time_created, message_id, ordinal`, openCodeCallColumns, strings.TrimSuffix(strings.Repeat("?, ", len(sessions)), ", ")), args...)
	if err != nil {
		return nil, fmt.Errorf("cannot query the OpenCode tool calls: %w", err)
	}
	defer rows.Close()
	var calls []openCodeCall
	for rows.Next() {
		var call openCodeCall
		var input string
		if err := rows.Scan(&call.Session, &call.Message, &call.ID, &call.Stored, &call.Updated, &call.Name, &call.Status, &input,
			&call.Child, &call.Created, &call.Completed); err != nil {
			return nil, fmt.Errorf("cannot read an OpenCode tool call: %w", err)
		}
		// an input that is no object reads as an empty one: such a call matches no rule
		if json.Unmarshal([]byte(input), &call.Input) != nil {
			call.Input = nil
		}
		calls = append(calls, call)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list the OpenCode tool calls: %w", err)
	}
	return calls, nil
}

// missionCalls are the tool calls of one session with their stored data, all of them or those of one tool name.
// They are bounded by the rows of limit and auditLimit bytes.
func (s openCodeStore) missionCalls(ctx context.Context, session, name string, limit storeLimit) ([]openCodeCall, error) {
	rows, err := s.tx.QueryContext(ctx, fmt.Sprintf(`select %s, data from session_part
		where type = 'tool' and session_id = ? and (? = '' or json_extract(data, '$.name') = ?)
		order by time_created, message_id, ordinal limit %d`, openCodeCallColumns, limit.rows+1), session, name, name)
	if err != nil {
		return nil, fmt.Errorf("cannot query the OpenCode tool calls: %w", err)
	}
	defer rows.Close()
	var calls []openCodeCall
	size := 0
	for rows.Next() {
		var call openCodeCall
		var input string
		if err := rows.Scan(&call.Session, &call.Message, &call.ID, &call.Stored, &call.Updated, &call.Name, &call.Status, &input,
			&call.Child, &call.Created, &call.Completed, &call.raw); err != nil {
			return nil, fmt.Errorf("cannot read an OpenCode tool call: %w", err)
		}
		size += len(call.raw)
		if size > auditLimit {
			return nil, errors.New(limit.oversize)
		}
		if json.Unmarshal([]byte(input), &call.Input) != nil {
			call.Input = nil
		}
		calls = append(calls, call)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list the OpenCode tool calls: %w", err)
	}
	if len(calls) > limit.rows {
		return nil, errors.New(limit.overflow)
	}
	if name != "subagent" {
		return calls, nil
	}
	messages, err := s.messages(ctx, session, "assistant", 0, limit)
	if err != nil { return nil, fmt.Errorf("cannot read migrated invocation producers: %w", err) }
	seen := map[string]bool{}
	for _, call := range calls {
		if call.ID == "" || seen[call.ID] { return nil, errors.New("ambiguous native invocation identity") }
		seen[call.ID] = true
	}
	for _, message := range messages {
		size += len(message.raw)
		if size > auditLimit { return nil, errors.New(limit.oversize) }
		var content struct { Content []json.RawMessage `json:"content"` }
		if err := json.Unmarshal([]byte(message.raw), &content); err != nil { return nil, fmt.Errorf("cannot read migrated invocation content: %w", err) }
		for _, body := range content.Content {
			var imported, retained struct {
				ID string `json:"id"`
				Type string `json:"type"`
				Name string `json:"name"`
				Tool string `json:"tool"`
				CallID string `json:"callID"`
				SessionID string `json:"sessionID"`
				MessageID string `json:"messageID"`
				State struct {
					Status string `json:"status"`
					Input map[string]any `json:"input"`
					Metadata map[string]any `json:"metadata"`
					Time struct { Start int64 `json:"start"`; End int64 `json:"end"` } `json:"time"`
				} `json:"state"`
				Time struct { Created int64 `json:"created"`; Completed int64 `json:"completed"` } `json:"time"`
			}
			var header struct { Type string `json:"type"`; Name string `json:"name"` }
			if err := json.Unmarshal(body, &header); err != nil { return nil, fmt.Errorf("cannot identify migrated invocation: %w", err) }
			if header.Type != "tool" || header.Name != "task" { continue }
			decoder := json.NewDecoder(bytes.NewReader(body))
			decoder.UseNumber()
			if err := decoder.Decode(&imported); err != nil { return nil, fmt.Errorf("cannot decode migrated invocation: %w", err) }
			if imported.SessionID != "" && imported.SessionID != session || imported.MessageID != "" && imported.MessageID != message.ID {
				return nil, errors.New("migrated invocation belongs to another producer")
			}
			if imported.ID == "" || seen[imported.ID] { return nil, errors.New("ambiguous migrated invocation identity") }
			seen[imported.ID] = true
			parts, err := s.tx.QueryContext(ctx, `select id, session_id, message_id, time_created, time_updated, data from part
				where session_id = ? and message_id = ? and json_extract(data, '$.callID') = ? order by id limit 2`, session, message.ID, imported.ID)
			if err != nil { return nil, fmt.Errorf("cannot corroborate migrated invocation: %w", err) }
			var part struct { ID, Session, Message, Raw string; Stored, Updated int64 }
			count := 0
			for parts.Next() {
				if err := parts.Scan(&part.ID, &part.Session, &part.Message, &part.Stored, &part.Updated, &part.Raw); err != nil {
					parts.Close()
					return nil, fmt.Errorf("cannot read retained invocation: %w", err)
				}
				count++
				size += len(part.Raw)
			}
			partErr := parts.Err()
			closeErr := parts.Close()
			if partErr != nil { return nil, fmt.Errorf("cannot list retained invocations: %w", partErr) }
			if closeErr != nil { return nil, fmt.Errorf("cannot close retained invocations: %w", closeErr) }
			if size > auditLimit { return nil, errors.New(limit.oversize) }
			if count != 1 { return nil, errors.New("missing or ambiguous retained invocation") }
			decoder = json.NewDecoder(strings.NewReader(part.Raw))
			decoder.UseNumber()
			if err := decoder.Decode(&retained); err != nil { return nil, fmt.Errorf("cannot decode retained invocation: %w", err) }
			if retained.Type != "tool" || retained.Tool != "task" || retained.CallID != imported.ID ||
				retained.ID != "" && retained.ID != part.ID || retained.SessionID != "" && retained.SessionID != session ||
				retained.MessageID != "" && retained.MessageID != message.ID ||
				!reflect.DeepEqual(imported.State.Input, retained.State.Input) || !reflect.DeepEqual(imported.State.Metadata, retained.State.Metadata) ||
				imported.State.Status != retained.State.Status || imported.Time.Created != retained.State.Time.Start || imported.Time.Completed != retained.State.Time.End {
				return nil, errors.New("migrated invocation disagrees with its retained native record")
			}
			if part.ID == "" || part.Stored <= 0 || part.Stored > imported.Time.Created || part.Updated < imported.Time.Completed ||
				imported.Time.Created <= 0 || imported.Time.Completed < imported.Time.Created || imported.State.Status != "completed" {
				return nil, errors.New("migrated invocation lacks completed native timing")
			}
			input, metadata := imported.State.Input, imported.State.Metadata
			role, validRole := input["subagent_type"].(string)
			child, validChild := metadata["sessionId"].(string)
			parent, validParent := metadata["parentSessionId"].(string)
			if input == nil || !validRole || role == "" || !validChild || child == "" || !validParent || parent != session {
				return nil, errors.New("migrated invocation lacks native role or ancestry")
			}
			if input["background"] != true { return nil, errors.New("migrated invocation is not a native background launch") }
			if alias, exists := input["agent"]; exists && alias != role { return nil, errors.New("conflicting migrated invocation roles") }
			if alias, exists := metadata["sessionID"]; exists && alias != child { return nil, errors.New("conflicting migrated child identities") }
			target := ""
			if raw, exists := input["task_id"]; exists {
				value, ok := raw.(string)
				if !ok || value == "" { return nil, errors.New("invalid migrated continuation target") }
				target = value
			}
			if alias, exists := input["sessionID"]; exists && (target == "" || alias != target) { return nil, errors.New("conflicting migrated continuation targets") }
			if target != "" && target != child { return nil, errors.New("migrated continuation targets another child") }
			coordinator, err := s.session(ctx, session)
			if err != nil { return nil, fmt.Errorf("cannot bind migrated coordinator: %w", err) }
			if message.Agent != coordinator.Agent || message.Finish != "tool-calls" || message.failed() || message.Created <= 0 ||
				message.Time.Created != message.Created || part.Stored < message.Created || message.Time.Completed < imported.Time.Completed {
				return nil, errors.New("migrated invocation lacks authenticated producer boundaries")
			}
			worker, err := s.session(ctx, child)
			if err != nil { return nil, fmt.Errorf("cannot bind migrated child: %w", err) }
			if worker.Parent != session || worker.Agent != role || realPath(worker.Directory) != realPath(coordinator.Directory) {
				return nil, errors.New("migrated invocation child ancestry or role mismatch")
			}
			promptEvidence := ""
			if target == "" {
				prompt, ok := input["prompt"].(string)
				if !ok || prompt == "" { return nil, errors.New("migrated original lacks its native prompt") }
				prompts, err := s.messages(ctx, child, "user", 0, messageLimit)
				if err != nil { return nil, fmt.Errorf("cannot bind migrated original prompt: %w", err) }
				if len(prompts) == 0 || prompts[0].Text != prompt || prompts[0].Created < imported.Time.Created ||
					prompts[0].Agent != "" && prompts[0].Agent != role {
					return nil, errors.New("migrated original child prompt or role mismatch")
				}
				for _, prompt := range prompts { size += len(prompt.raw) }
				promptEvidence = fmt.Sprintf("%s\n%d\n%s", prompts[0].ID, prompts[0].Created, prompts[0].raw)
			}
			call := openCodeCall{ID: imported.ID, Session: session, Message: message.ID, Stored: part.Stored, Updated: part.Updated,
				Name: "subagent", Status: imported.State.Status, Child: child, Created: imported.Time.Created, Completed: imported.Time.Completed}
			input["agent"], input["sessionID"] = role, target
			normalized, err := json.Marshal(input)
			if err != nil { return nil, fmt.Errorf("cannot normalize migrated invocation: %w", err) }
			if err := json.Unmarshal(normalized, &call.Input); err != nil { return nil, fmt.Errorf("cannot read migrated invocation inputs: %w", err) }
			call.raw = fmt.Sprintf("%s\n%s\nretained-part %s %s %s %d %d\n%s", body, part.Raw, part.ID, part.Session, part.Message, part.Stored, part.Updated, promptEvidence)
			if size > auditLimit { return nil, errors.New(limit.oversize) }
			calls = append(calls, call)
			if len(calls) > limit.rows { return nil, errors.New(limit.overflow) }
		}
	}
	return calls, nil
}

// messages are the messages of a session written at or after from, in their order, all of them or those of one type.
// They are bounded by the rows of limit and auditLimit bytes.
func (s openCodeStore) messages(ctx context.Context, session, kind string, from int64, limit storeLimit) ([]openCodeStoreMessage, error) {
	rows, err := s.tx.QueryContext(ctx, fmt.Sprintf(`select id, type, time_created, data from session_message
		where session_id = ? and (? = '' or type = ?) and time_created >= ? order by seq, id limit %d`, limit.rows+1), session, kind, kind, from)
	if err != nil {
		return nil, fmt.Errorf("cannot query the OpenCode messages: %w", err)
	}
	defer rows.Close()
	var messages []openCodeStoreMessage
	size := 0
	for rows.Next() {
		var message openCodeStoreMessage
		if err := rows.Scan(&message.ID, &message.Type, &message.Created, &message.raw); err != nil {
			return nil, fmt.Errorf("cannot read an OpenCode message: %w", err)
		}
		size += len(message.raw)
		if size > auditLimit {
			return nil, errors.New(limit.oversize)
		}
		if err := json.Unmarshal([]byte(message.raw), &message); err != nil {
			return nil, fmt.Errorf("cannot decode OpenCode message %s: %w", message.ID, err)
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list the OpenCode messages: %w", err)
	}
	if len(messages) > limit.rows {
		return nil, errors.New(limit.overflow)
	}
	return messages, nil
}

func (s openCodeStore) message(ctx context.Context, session, id string) (openCodeStoreMessage, error) {
	message := openCodeStoreMessage{ID: id}
	err := s.tx.QueryRowContext(ctx, `select type, time_created, data from session_message where session_id = ? and id = ?`, session, id).
		Scan(&message.Type, &message.Created, &message.raw)
	if err != nil {
		return openCodeStoreMessage{}, fmt.Errorf("cannot read OpenCode message %s: %w", id, err)
	}
	if len(message.raw) > auditLimit {
		return openCodeStoreMessage{}, errors.New(messageLimit.oversize)
	}
	if err := json.Unmarshal([]byte(message.raw), &message); err != nil {
		return openCodeStoreMessage{}, fmt.Errorf("cannot decode OpenCode message %s: %w", id, err)
	}
	return message, nil
}

func (s openCodeStore) texts(ctx context.Context, session, message string) ([]openCodeText, error) {
	rows, err := s.tx.QueryContext(ctx, fmt.Sprintf(`select time_created, coalesce(json_extract(data, '$.text'), '') from session_part
		where session_id = ? and message_id = ? and type = 'text' order by ordinal limit %d`, verdictLimit.rows+1), session, message)
	if err != nil {
		return nil, fmt.Errorf("cannot query the OpenCode message text: %w", err)
	}
	defer rows.Close()
	var texts []openCodeText
	size := 0
	for rows.Next() {
		var text openCodeText
		if err := rows.Scan(&text.Created, &text.Text); err != nil {
			return nil, fmt.Errorf("cannot read the OpenCode message text: %w", err)
		}
		size += len(text.Text)
		if size > auditLimit {
			return nil, errors.New(verdictLimit.oversize)
		}
		texts = append(texts, text)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cannot list the OpenCode message text: %w", err)
	}
	if len(texts) > verdictLimit.rows {
		return nil, errors.New(verdictLimit.overflow)
	}
	return texts, nil
}
