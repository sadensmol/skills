-- +goose Up
ALTER TABLE run_repo ADD COLUMN pr_conflict_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE run_repo ADD COLUMN merge_wanted INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE run_repo DROP COLUMN merge_wanted;
ALTER TABLE run_repo DROP COLUMN pr_conflict_sha;
