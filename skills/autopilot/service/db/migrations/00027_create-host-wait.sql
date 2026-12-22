-- +goose Up
-- One row per run that waits for a host request the control room sent; the next tell to the run ends it.
CREATE TABLE host_wait (
    issue_key TEXT PRIMARY KEY REFERENCES run (issue_key),
    request TEXT NOT NULL,
    created_at TEXT NOT NULL,
    escalated_at TEXT
);

-- +goose Down
DROP TABLE host_wait;
