package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

type Fixture struct { db *sql.DB }

func NewFixture(db *sql.DB) *Fixture { return &Fixture{db: db} }

func (f *Fixture) Latest(ctx context.Context, key domain.IssueKey, repo string) (domain.FixtureGeneration, error) {
	var raw string
	err := f.db.QueryRowContext(ctx, `SELECT state FROM fixture_generation WHERE issue_key = ? AND repo = ? ORDER BY revision DESC LIMIT 1`, key, repo).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) { return domain.FixtureGeneration{}, nil }
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot read fixture generation: %w", err) }
	var result domain.FixtureGeneration
	if err := json.Unmarshal([]byte(raw), &result); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot decode fixture generation: %w", err) }
	if result.Revision <= 0 || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(result.ID) { return domain.FixtureGeneration{}, errors.New("stored fixture generation identity is invalid") }
	switch result.Stage {
	case "reserved", "prepared", "accepted", "gated", "reviewed":
	default: return domain.FixtureGeneration{}, errors.New("stored fixture generation stage is invalid")
	}
	return result, nil
}

func (f *Fixture) Branch(ctx context.Context, key domain.IssueKey, repo string) (string, error) {
	generation, err := f.Latest(ctx, key, repo)
	if err != nil { return "", err }
	if generation.Stage == "reserved" { return "", errors.New("reserved fixture generation requires fixture-prepare before session revival") }
	return generation.Branch, nil
}

type AppendFixtureData struct {
	Run domain.Run
	Repo string
	Expected int
	Next domain.FixtureGeneration
	Now time.Time
}

func (f *Fixture) Append(ctx context.Context, d AppendFixtureData) (domain.FixtureGeneration, error) {
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot reserve fixture transition: %w", err) }
	defer tx.Rollback()
	run, err := scanRun(tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT %s FROM run WHERE issue_key = ?`, runColumns), d.Run.IssueKey))
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot check fixture run: %w", err) }
	unchanged:=reflect.DeepEqual(run,d.Run) && run.EndedAt.IsZero() && run.Pause==domain.PauseNone
	if (d.Next.Stage=="accepted" || d.Next.Stage=="gated") && domain.QAStepActive(ctx,d.Run.IssueKey) {
		unchanged=d.Run.FixtureCompletionMatches(run,true)
	}
	if !unchanged { return domain.FixtureGeneration{}, errors.New("fixture run or lineage changed before transition") }
	var revision int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision), 0) FROM fixture_generation WHERE issue_key = ? AND repo = ?`, run.IssueKey, d.Repo).Scan(&revision); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot check fixture predecessor: %w", err) }
	if revision != d.Expected { return domain.FixtureGeneration{}, errors.New("fixture predecessor changed; transition refused") }
	var previous domain.FixtureGeneration
	if revision > 0 {
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM fixture_generation WHERE issue_key = ? AND repo = ? AND revision = ?`, run.IssueKey, d.Repo, revision).Scan(&raw); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot read fixture predecessor state: %w", err) }
		if err := json.Unmarshal([]byte(raw), &previous); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot decode fixture predecessor state: %w", err) }
	}
	if !previous.Permits(d.Next) { return domain.FixtureGeneration{}, errors.New("fixture transition does not preserve its immutable predecessor") }
	if revision == 0 {
		var testsSHA, raw string
		if err := tx.QueryRowContext(ctx, `SELECT red_tests_sha, red_criteria_tests FROM run_repo WHERE issue_key = ? AND repo = ?`, run.IssueKey, d.Repo).Scan(&testsSHA, &raw); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot check original fixture proof: %w", err) }
		var claims []domain.CriterionTest
		if err := json.Unmarshal([]byte(raw), &claims); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot decode original fixture proof: %w", err) }
		stored, ok := (domain.RedBase{CriteriaTests:claims}).FixtureCheckpoint()
		parent, valid := d.Next.Predecessor.FixtureCheckpoint()
		if !ok || !valid || stored.Receipt != parent.Receipt || testsSHA != d.Next.Predecessor.TestsSHA { return domain.FixtureGeneration{}, errors.New("original fixture receipt changed before reservation") }
	}
	d.Next.Revision = revision + 1
	body, err := json.Marshal(d.Next)
	if err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot encode fixture transition: %w", err) }
	if _, err := tx.ExecContext(ctx, `INSERT INTO fixture_generation (issue_key, repo, revision, state, created_at) VALUES (?, ?, ?, ?, ?)`, run.IssueKey, d.Repo, d.Next.Revision, string(body), formatTime(d.Now)); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot append fixture transition: %w", err) }
	if err := tx.Commit(); err != nil { return domain.FixtureGeneration{}, fmt.Errorf("cannot commit fixture transition: %w", err) }
	return d.Next, nil
}
