-- +goose Up
CREATE TABLE fixture_generation (
    issue_key TEXT NOT NULL,
    repo TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (issue_key, repo, revision),
    CONSTRAINT fixture_generation_issue_key_repo_run_repo_issue_key_repo_fk FOREIGN KEY (issue_key, repo) REFERENCES run_repo (issue_key, repo)
);

-- +goose StatementBegin
CREATE TRIGGER fixture_generation_no_update BEFORE UPDATE ON fixture_generation
BEGIN
    SELECT RAISE(ABORT, 'fixture generation history is immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER fixture_generation_no_delete BEFORE DELETE ON fixture_generation
BEGIN
    SELECT RAISE(ABORT, 'fixture generation history is immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER run_repo_fixture_proof_no_update
BEFORE UPDATE OF red_base_sha, red_tests_sha, red_test_ids, red_qa_files, red_criteria_tests, red_reproofs ON run_repo
WHEN EXISTS (SELECT 1 FROM fixture_generation WHERE issue_key = OLD.issue_key AND repo = OLD.repo)
BEGIN
    SELECT RAISE(ABORT, 'fixture predecessor proof is immutable');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER run_repo_fixture_no_delete BEFORE DELETE ON run_repo
WHEN EXISTS (SELECT 1 FROM fixture_generation WHERE issue_key = OLD.issue_key AND repo = OLD.repo)
BEGIN
    SELECT RAISE(ABORT, 'fixture predecessor proof is immutable');
END;
-- +goose StatementEnd

-- +goose Down
