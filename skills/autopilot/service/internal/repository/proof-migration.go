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

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ProofMigration struct { db *sql.DB }

func NewProofMigration(db *sql.DB) *ProofMigration { return &ProofMigration{db: db} }

func (p *ProofMigration) Latest(ctx context.Context, key domain.IssueKey, repo string) (domain.ProofMigrationGeneration, error) {
	var body string
	err := p.db.QueryRowContext(ctx, `SELECT state FROM proof_migration WHERE issue_key = ? AND repo = ? ORDER BY revision DESC LIMIT 1`, key, repo).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) { return domain.ProofMigrationGeneration{}, nil }
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot read proof migration: %w", err) }
	var value domain.ProofMigrationGeneration
	if err := json.Unmarshal([]byte(body), &value); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot decode proof migration: %w", err) }
	if value.Version != 1 || value.Revision <= 0 || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(value.ID) {
		return domain.ProofMigrationGeneration{}, errors.New("stored proof migration identity is invalid")
	}
	switch value.Stage {
	case "reserved", "accepted", "gated", "reviewed":
		return value, nil
	}
	return domain.ProofMigrationGeneration{}, errors.New("stored proof migration stage is invalid")
}

type AppendProofMigrationData struct {
	Run domain.Run
	Repo string
	Expected int
	Next domain.ProofMigrationGeneration
	Now time.Time
}

func (p *ProofMigration) Append(ctx context.Context, d AppendProofMigrationData) (domain.ProofMigrationGeneration, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot begin proof migration: %w", err) }
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			log.Error().Ctx(ctx).Err(err).Msgf("cannot roll back proof migration for %s", d.Run.IssueKey)
		}
	}()
	run, err := scanRun(tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT %s FROM run WHERE issue_key = ?`, runColumns), d.Run.IssueKey))
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot check migration run: %w", err) }
	matches := reflect.DeepEqual(run, d.Run) && run.EndedAt.IsZero() && run.Pause == domain.PauseNone
	if (d.Next.Stage == "accepted" || d.Next.Stage == "gated") && domain.QAStepActive(ctx, run.IssueKey) {
		matches = d.Run.FixtureCompletionMatches(run, true)
	}
	if !matches { return domain.ProofMigrationGeneration{}, errors.New("migration run or lineage changed before append") }
	var revision, fixtures int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision), 0) FROM proof_migration WHERE issue_key = ? AND repo = ?`, run.IssueKey, d.Repo).Scan(&revision); err != nil {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot check migration revision: %w", err)
	}
	if revision != d.Expected { return domain.ProofMigrationGeneration{}, errors.New("migration predecessor revision changed") }
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixture_generation WHERE issue_key = ? AND repo = ?`, run.IssueKey, d.Repo).Scan(&fixtures); err != nil {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot check fixture mode: %w", err)
	}
	if fixtures != 0 { return domain.ProofMigrationGeneration{}, errors.New("fixture and ordinary migrations cannot share a proof") }
	var previous domain.ProofMigrationGeneration
	if revision > 0 {
		var body string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM proof_migration WHERE issue_key = ? AND repo = ? AND revision = ?`, run.IssueKey, d.Repo, revision).Scan(&body); err != nil {
			return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot read migration predecessor: %w", err)
		}
		if err := json.Unmarshal([]byte(body), &previous); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot decode migration predecessor: %w", err) }
	}
	if !previous.Permits(d.Next) { return domain.ProofMigrationGeneration{}, errors.New("migration transition does not preserve its predecessor") }
	if d.Next.Stage == "gated" && (d.Next.Gate.IssueKey != run.IssueKey || d.Next.Gate.Repo != d.Repo) {
		return domain.ProofMigrationGeneration{}, errors.New("migration gate belongs to another issue or repository")
	}
	var proof domain.RedBase
	proof.Repo = d.Repo
	var ids, files, claims, reproofs string
	if err := tx.QueryRowContext(ctx, `SELECT red_base_sha, red_tests_sha, red_test_ids, red_qa_files, red_criteria_tests, red_reproofs FROM run_repo WHERE issue_key = ? AND repo = ?`, run.IssueKey, d.Repo).Scan(
		&proof.BaseSHA, &proof.TestsSHA, &ids, &files, &claims, &reproofs,
	); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot read original migration proof: %w", err) }
	for _, item := range []struct { body string; target any }{
		{body: ids, target: &proof.TestIDs}, {body: files, target: &proof.QAFiles},
		{body: claims, target: &proof.CriteriaTests}, {body: reproofs, target: &proof.ReProofs},
	} {
		if err := json.Unmarshal([]byte(item.body), item.target); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot decode original migration proof: %w", err) }
	}
	if len(proof.TestIDs) == 0 { proof.TestIDs = nil }
	if len(proof.QAFiles) == 0 { proof.QAFiles = nil }
	if len(proof.CriteriaTests) == 0 { proof.CriteriaTests = nil }
	if len(proof.ReProofs) == 0 { proof.ReProofs = nil }
	if !reflect.DeepEqual(proof, d.Next.Predecessor) { return domain.ProofMigrationGeneration{}, errors.New("original migration proof changed before append") }
	d.Next.Revision = revision + 1
	body, err := json.Marshal(d.Next)
	if err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot encode migration: %w", err) }
	if _, err := tx.ExecContext(ctx, `INSERT INTO proof_migration (issue_key, repo, revision, state, created_at) VALUES (?, ?, ?, ?, ?)`, run.IssueKey, d.Repo, d.Next.Revision, string(body), formatTime(d.Now)); err != nil {
		return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot append migration: %w", err)
	}
	if err := tx.Commit(); err != nil { return domain.ProofMigrationGeneration{}, fmt.Errorf("cannot commit migration: %w", err) }
	return d.Next, nil
}
