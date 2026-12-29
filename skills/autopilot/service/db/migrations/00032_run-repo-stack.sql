-- +goose Up
ALTER TABLE run_repo ADD COLUMN stack_key TEXT NOT NULL DEFAULT '';
ALTER TABLE run_repo ADD COLUMN stack_pr_url TEXT NOT NULL DEFAULT '';
ALTER TABLE run_repo ADD COLUMN stack_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE run_repo ADD COLUMN merge_after TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE run_repo DROP COLUMN merge_after;
ALTER TABLE run_repo DROP COLUMN stack_branch;
ALTER TABLE run_repo DROP COLUMN stack_pr_url;
ALTER TABLE run_repo DROP COLUMN stack_key;
