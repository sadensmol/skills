-- +goose Up
ALTER TABLE intake_request ADD COLUMN test_repo TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE intake_request DROP COLUMN test_repo;
