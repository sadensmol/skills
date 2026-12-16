-- +goose Up
ALTER TABLE run ADD COLUMN provider TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE run DROP COLUMN provider;
