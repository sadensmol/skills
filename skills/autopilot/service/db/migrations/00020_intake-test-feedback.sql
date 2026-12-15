-- +goose Up
ALTER TABLE intake_request ADD COLUMN reply_thread_ts TEXT NOT NULL DEFAULT '';
ALTER TABLE intake_request ADD COLUMN reply_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE intake_request ADD COLUMN reply_acknowledged INTEGER NOT NULL DEFAULT 0;
ALTER TABLE intake_request ADD COLUMN reply_answer TEXT NOT NULL DEFAULT '';
ALTER TABLE intake_request ADD COLUMN reply_card_ts TEXT NOT NULL DEFAULT '';
ALTER TABLE intake_request ADD COLUMN reply_card_text TEXT NOT NULL DEFAULT '';
ALTER TABLE intake_request ADD COLUMN fix_requested INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX intake_request_reply_id_uq ON intake_request (reply_id) WHERE reply_id <> 0;

-- +goose Down
