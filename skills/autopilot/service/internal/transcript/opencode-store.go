package transcript

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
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
// snapshot. It is the only code that knows their layout and JSON paths; the tables of OpenCode 1 are not read.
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

// openCodeCall is one tool call: a session_part row of type tool.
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
