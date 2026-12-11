-- +goose Up
-- One row per phase move of a run, so the status board can tell how long the rest of a run takes.
CREATE TABLE run_phase (
    id INTEGER PRIMARY KEY,
    issue_key TEXT NOT NULL,
    phase TEXT NOT NULL,
    at TEXT NOT NULL
);

-- the runs of before this table give the time of a whole run, and the active runs their phase of now
INSERT INTO run_phase (issue_key, phase, at) SELECT issue_key, 'todo', created_at FROM run WHERE phase = 'done' AND ended_at IS NOT NULL;
INSERT INTO run_phase (issue_key, phase, at) SELECT issue_key, 'done', ended_at FROM run WHERE phase = 'done' AND ended_at IS NOT NULL;
INSERT INTO run_phase (issue_key, phase, at) SELECT issue_key, phase, updated_at FROM run WHERE ended_at IS NULL;

-- +goose StatementBegin
CREATE TRIGGER run_phase_on_insert AFTER INSERT ON run
BEGIN
    INSERT INTO run_phase (issue_key, phase, at) VALUES (NEW.issue_key, NEW.phase, NEW.created_at);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER run_phase_on_update AFTER UPDATE OF phase ON run WHEN NEW.phase <> OLD.phase
BEGIN
    INSERT INTO run_phase (issue_key, phase, at) VALUES (NEW.issue_key, NEW.phase, NEW.updated_at);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER run_phase_on_update;
DROP TRIGGER run_phase_on_insert;
DROP TABLE run_phase;
