-- +goose Up
ALTER TABLE run ADD COLUMN harness TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE run DROP COLUMN harness;
