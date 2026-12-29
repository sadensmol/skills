-- +goose Up
CREATE TABLE run_harness_segment (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    issue_key TEXT NOT NULL,
    seq INTEGER NOT NULL,
    harness TEXT NOT NULL,
    provider TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    agent_session TEXT NOT NULL DEFAULT '',
    phase TEXT NOT NULL DEFAULT '',
    trigger TEXT NOT NULL DEFAULT '',
    decision_id TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    ended_at TEXT
);

CREATE UNIQUE INDEX run_harness_segment_issue_key_seq_uq ON run_harness_segment (issue_key, seq);

-- +goose Down
DROP INDEX run_harness_segment_issue_key_seq_uq;
DROP TABLE run_harness_segment;
