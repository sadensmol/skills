-- +goose Up
-- The head commit that an auto merge is wanted for; empty when the owner wanted the merge.
ALTER TABLE run_repo ADD COLUMN merge_wanted_sha TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE run_repo DROP COLUMN merge_wanted_sha;
