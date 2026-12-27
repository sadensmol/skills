-- +goose Up
CREATE TABLE document_review_event (
    review_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('opened', 'approved', 'equivalent-head')),
    issue_key TEXT NOT NULL,
    repo TEXT NOT NULL,
    sha TEXT NOT NULL,
    content_sha256 TEXT NOT NULL,
    snapshot_sha256 TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL DEFAULT '' CHECK (source IN ('', 'review-page', 'slack-button', 'thread-reply', 'native-adoption')),
    evidence TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    PRIMARY KEY (review_id, kind, sha),
    CHECK ((kind IN ('opened', 'equivalent-head') AND source = '') OR (kind = 'approved' AND source <> ''))
);

CREATE UNIQUE INDEX document_review_event_review_id_kind_uq ON document_review_event (review_id, kind) WHERE kind IN ('opened', 'approved');

-- +goose StatementBegin
CREATE TRIGGER document_review_event_no_update BEFORE UPDATE ON document_review_event
BEGIN
    SELECT RAISE(ABORT, 'document review events are immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER document_review_event_no_delete BEFORE DELETE ON document_review_event
BEGIN
    SELECT RAISE(ABORT, 'document review events are immutable');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER document_review_event_no_delete;
DROP TRIGGER document_review_event_no_update;
DROP INDEX document_review_event_review_id_kind_uq;
DROP TABLE document_review_event;
