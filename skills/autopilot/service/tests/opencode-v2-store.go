package tests

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// NewOpenCodeV2Store builds a session database from the rows OpenCode 2.5.1 recorded in
// testdata/opencode-v2/store.sql (see the README there) and returns its path.
func NewOpenCodeV2Store(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	script, err := os.ReadFile(filepath.Join(filepath.Dir(file), "testdata", "opencode-v2", "store.sql"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec(string(script))
	require.NoError(t, err)
	require.NoError(t, db.Close())
	return path
}

// OpenCodeV2Session is a session_v2 row; the columns a test leaves out get the recorded defaults.
type OpenCodeV2Session struct {
	ID        string
	Parent    string
	Directory string
	Agent     string
	Created   int64
	Archived  int64
}

func AddOpenCodeV2Session(t *testing.T, db *sql.DB, s OpenCodeV2Session) {
	t.Helper()
	_, err := db.Exec(`insert into session_v2 (id, project_id, parent_id, slug, directory, version, agent, time_created, time_updated, time_archived)
		values (?, 'project', nullif(?, ''), ?, ?, '2.5.1', nullif(?, ''), ?, ?, nullif(?, 0))`,
		s.ID, s.Parent, s.ID, s.Directory, s.Agent, s.Created, s.Created, s.Archived)
	require.NoError(t, err)
}

// OpenCodeV2Message is a session_message row; its seq is its creation time.
type OpenCodeV2Message struct {
	ID      string
	Session string
	Type    string
	Created int64
	Data    map[string]any
}

// AddOpenCodeV2Message inserts the message with data.time.created set to its creation time unless the data has a time.
func AddOpenCodeV2Message(t *testing.T, db *sql.DB, m OpenCodeV2Message) {
	t.Helper()
	data := map[string]any{"time": map[string]any{"created": m.Created}}
	for key, value := range m.Data {
		data[key] = value
	}
	body, err := json.Marshal(data)
	require.NoError(t, err)
	_, err = db.Exec(`insert into session_message (id, session_id, type, seq, time_created, time_updated, data) values (?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Session, m.Type, m.Created, m.Created, m.Created, string(body))
	require.NoError(t, err)
}

// OpenCodeV2Part is a session_part row. A tool part takes its call id from Data["id"].
type OpenCodeV2Part struct {
	Message string
	Session string
	Ordinal int
	Created int64
	Updated int64
	Data    map[string]any
}

// AddOpenCodeV2Part inserts the part; its type is Data["type"] and its update time is its creation time unless set.
func AddOpenCodeV2Part(t *testing.T, db *sql.DB, p OpenCodeV2Part) {
	t.Helper()
	if p.Updated == 0 {
		p.Updated = p.Created
	}
	body, err := json.Marshal(p.Data)
	require.NoError(t, err)
	_, err = db.Exec(`insert into session_part (message_id, session_id, ordinal, type, call_id, time_created, time_updated, data) values (?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Message, p.Session, p.Ordinal, p.Data["type"], p.Data["id"], p.Created, p.Updated, string(body))
	require.NoError(t, err)
}

// OpenCodeV2ToolData is a tool call as OpenCode 2 stores it in session_part.data.
type OpenCodeV2ToolData struct {
	ID        string
	Name      string
	Status    string
	Input     map[string]any
	Metadata  map[string]any
	Created   int64
	Completed int64
}

// OpenCodeV2Tool is the stored data of the tool call.
func OpenCodeV2Tool(d OpenCodeV2ToolData) map[string]any {
	state := map[string]any{"status": d.Status, "input": d.Input}
	if d.Metadata != nil {
		state["metadata"] = d.Metadata
	}
	times := map[string]any{"created": d.Created}
	if d.Completed != 0 {
		times["ran"], times["completed"] = d.Completed, d.Completed
	}
	return map[string]any{"type": "tool", "id": d.ID, "name": d.Name, "executed": false, "state": state, "time": times}
}
