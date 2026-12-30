-- +goose Up
ALTER TABLE run_repo ADD COLUMN red_upstream_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE run_repo ADD COLUMN red_upstream_test_ids TEXT NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE run_repo DROP COLUMN red_upstream_test_ids;
ALTER TABLE run_repo DROP COLUMN red_upstream_sha;
