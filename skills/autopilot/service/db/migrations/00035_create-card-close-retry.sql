-- +goose Up
-- One row per Slack card whose close failed; a successful close deletes it.
CREATE TABLE card_close_retry (
    channel_id TEXT NOT NULL,
    ts TEXT NOT NULL,
    thread_ts TEXT NOT NULL,
    failures INTEGER NOT NULL,
    next_attempt_at TEXT NOT NULL,
    abandoned_at TEXT,
    reported_at TEXT,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (channel_id, ts)
);

-- +goose Down
DROP TABLE card_close_retry;
