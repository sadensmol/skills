-- +goose Up
-- One row per issue that waits for its blockers in Linear; the service starts its run when they are done.
CREATE TABLE issue_wait (
    issue_key TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL,
    thread_ts TEXT NOT NULL,
    -- after_keys are the blockers the control room named, comma separated; Linear's blocked-by relations count too.
    after_keys TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    ended_at TEXT
);

-- +goose Down
DROP TABLE issue_wait;
