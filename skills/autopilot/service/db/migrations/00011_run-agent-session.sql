-- +goose Up
ALTER TABLE run ADD COLUMN agent_session TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE run DROP COLUMN agent_session;
