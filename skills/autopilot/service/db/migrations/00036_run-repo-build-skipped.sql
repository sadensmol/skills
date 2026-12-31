-- +goose Up
ALTER TABLE run_repo ADD COLUMN merge_build_skipped INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE run_repo DROP COLUMN merge_build_skipped;
