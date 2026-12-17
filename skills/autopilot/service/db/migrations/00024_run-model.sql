-- +goose Up
ALTER TABLE run ADD COLUMN model TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE run DROP COLUMN model;
