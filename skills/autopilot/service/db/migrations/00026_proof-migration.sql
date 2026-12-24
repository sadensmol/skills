-- +goose Up
CREATE TABLE proof_migration (
    issue_key TEXT NOT NULL,
    repo TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (issue_key, repo, revision),
    CONSTRAINT proof_migration_issue_key_repo_run_repo_issue_key_repo_fk
        FOREIGN KEY (issue_key, repo) REFERENCES run_repo (issue_key, repo)
);

-- +goose StatementBegin
CREATE TRIGGER proof_migration_no_update BEFORE UPDATE ON proof_migration
BEGIN
    SELECT RAISE(ABORT, 'ordinary proof migration history is immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER proof_migration_no_delete BEFORE DELETE ON proof_migration
BEGIN
    SELECT RAISE(ABORT, 'ordinary proof migration history is immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER run_repo_migration_proof_no_update
BEFORE UPDATE OF red_base_sha, red_tests_sha, red_test_ids, red_qa_files, red_criteria_tests, red_reproofs ON run_repo
WHEN EXISTS (SELECT 1 FROM proof_migration WHERE issue_key = OLD.issue_key AND repo = OLD.repo)
BEGIN
    SELECT RAISE(ABORT, 'ordinary predecessor proof is immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER run_repo_migration_no_delete BEFORE DELETE ON run_repo
WHEN EXISTS (SELECT 1 FROM proof_migration WHERE issue_key = OLD.issue_key AND repo = OLD.repo)
BEGIN
    SELECT RAISE(ABORT, 'ordinary predecessor proof is immutable');
END;
-- +goose StatementEnd

-- +goose Down
