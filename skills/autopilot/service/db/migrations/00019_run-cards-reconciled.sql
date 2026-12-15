-- +goose Up
ALTER TABLE run ADD COLUMN cards_reconciled_at TEXT;
ALTER TABLE run ADD COLUMN cards_reconciliation_requested_at TEXT;

-- +goose Down
