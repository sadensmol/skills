-- +goose Up
ALTER TABLE run ADD COLUMN issue_created_at TEXT;

-- +goose Down
