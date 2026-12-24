-- +goose Up
CREATE TABLE channel_message (
    channel_id TEXT NOT NULL,
    ts         TEXT NOT NULL,
    user_id    TEXT NOT NULL,
    text       TEXT NOT NULL,
    files      TEXT NOT NULL,
    taken_at   TEXT NOT NULL,
    PRIMARY KEY (channel_id, ts)
);

-- +goose Down
DROP TABLE channel_message;
