-- +goose Up
ALTER TABLE verdict ADD COLUMN merge_parent TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE verdict DROP COLUMN merge_parent;
