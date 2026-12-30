-- +goose Up
-- A run set aside: it cannot finish now, so the scheduler skips it until aside_until, or until the owner replies when
-- aside_until is NULL. aside_at is NULL for a run that is not set aside.
ALTER TABLE run ADD COLUMN aside_at TEXT;
ALTER TABLE run ADD COLUMN aside_until TEXT;
ALTER TABLE run ADD COLUMN aside_reason TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE run DROP COLUMN aside_reason;
ALTER TABLE run DROP COLUMN aside_until;
ALTER TABLE run DROP COLUMN aside_at;
