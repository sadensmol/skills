-- +goose Up
CREATE TABLE taken_message (
    channel_id TEXT NOT NULL,
    ts         TEXT NOT NULL,
    thread_ts  TEXT NOT NULL,
    taken_at   TEXT NOT NULL,
    PRIMARY KEY (channel_id, ts)
);

-- +goose Down
DROP TABLE taken_message;
