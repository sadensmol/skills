package tests_test

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/db"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
	"github.com/sadensmol/autopilot/tests"
)

const migrationsCount = 26

type StoreTestSuite struct {
	tests.Suite
}

func TestStoreTestSuite(t *testing.T) {
	suite.Run(t, &StoreTestSuite{})
}

func (s *StoreTestSuite) TestMigrationsApplyOnEmptyDB() {
	var version int
	s.Require().NoError(s.DB.QueryRowContext(s.Ctx, `SELECT MAX(version_id) FROM goose_db_version`).Scan(&version))
	s.Equal(migrationsCount, version)

	for _, table := range []string{"run", "run_loop", "run_repo", "ask", "verdict", "fixture_generation"} {
		s.Zero(s.CountRows(table), table)
	}
}

func (s *StoreTestSuite) TestIssueDateMigrationLeavesExistingRunDatesUnknown() {
	path := filepath.Join(s.T().TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	s.Require().NoError(err)
	migrations, err := fs.Sub(db.Migrations, "migrations")
	s.Require().NoError(err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, legacy, migrations)
	s.Require().NoError(err)
	_, err = provider.UpTo(s.Ctx, 21)
	s.Require().NoError(err)
	stamp := s.Clock.Now().UTC().Format(time.RFC3339)
	_, err = legacy.ExecContext(s.Ctx, `insert into run(issue_key,product,channel_id,request_ts,thread_ts,phase,created_at,updated_at,priority)
		values ('ACM-1','widgets','C1','1','1','review',?,?,2);
		insert into run_repo(issue_key,repo,red_base_sha,red_tests_sha,created_at,updated_at) values ('ACM-1','api','base','tests',?,?);
		insert into run_loop(issue_key,loop,count,updated_at) values ('ACM-1','gate',2,?);`, stamp, stamp, stamp, stamp, stamp)
	s.Require().NoError(err)
	s.Require().NoError(legacy.Close())
	upgraded, err := repository.Open(s.Ctx, path)
	s.Require().NoError(err)
	defer func() { s.Require().NoError(upgraded.Close()) }()
	runs := repository.NewRun(upgraded)
	run, err := runs.FindByKey(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.True(run.IssueCreatedAt.IsZero())
	s.Equal(s.Clock.Now().UTC(), run.CreatedAt)
	s.Equal(domain.Phase("review"), run.Phase)
	s.Equal(domain.PriorityHigh, run.Priority)
	repos, err := runs.Repos(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Require().Len(repos, 1)
	s.Equal("base", repos[0].RedBaseSHA)
	loops, err := runs.Loops(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Equal(2, loops[domain.LoopGate])
}

func (s *StoreTestSuite) TestDataSurvivesRestart() {
	runs := repository.NewRun(s.DB)
	asks := repository.NewAsk(s.DB)
	verdicts := repository.NewVerdict(s.DB)
	now := s.Clock.Now()

	_, err := runs.Create(s.Ctx, domain.Run{
		IssueKey: "ACM-1", Product: "widgets", ChannelID: "C1", RequestTS: "1.1", ThreadTS: "1.1", Phase: domain.Phase("planning"),
		IssueCreatedAt: now.Add(-48*time.Hour).Add(123456789*time.Nanosecond),
	}, now)
	s.Require().NoError(err)
	s.Require().NoError(runs.SetRedBase(s.Ctx, "ACM-1", domain.RedBase{Repo: "acme-api", BaseSHA: "aaa", TestsSHA: "bbb"}, now))
	_, err = runs.IncLoop(s.Ctx, "ACM-1", domain.LoopGate, now)
	s.Require().NoError(err)
	_, err = asks.Create(s.Ctx, repository.CreateAskData{IssueKey: "ACM-1", Question: "which db?", Now: now})
	s.Require().NoError(err)
	s.Require().NoError(verdicts.Save(s.Ctx, domain.Verdict{
		IssueKey: "ACM-1", Repo: "acme-api", SHA: "bbb", Checks: []domain.CheckResult{{Name: "mutation", Status: domain.CheckPass}},
	}, now))

	s.Require().NoError(s.DB.Close())
	reopened, err := repository.Open(s.Ctx, s.DBPath)
	s.Require().NoError(err)
	s.DB = reopened

	var version int
	s.Require().NoError(s.DB.QueryRowContext(s.Ctx, `SELECT MAX(version_id) FROM goose_db_version`).Scan(&version))
	s.Equal(migrationsCount, version)

	run, err := repository.NewRun(s.DB).FindByKey(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Equal(domain.Phase("planning"), run.Phase)
	s.Equal(now.UTC(), run.CreatedAt)
	s.Equal(now.Add(-48*time.Hour).Add(123456789*time.Nanosecond).UTC(), run.IssueCreatedAt)
	reds, err := repository.NewRun(s.DB).Repos(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Equal([]domain.RunRepo{{Repo: "acme-api", RedBaseSHA: "aaa", RedTestsSHA: "bbb"}}, reds)
	loops, err := repository.NewRun(s.DB).Loops(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Equal(map[domain.Loop]int{domain.LoopGate: 1}, loops)
	open, err := repository.NewAsk(s.DB).FindOpen(s.Ctx, "ACM-1")
	s.Require().NoError(err)
	s.Equal("which db?", open.Question)
	latest, err := repository.NewVerdict(s.DB).Latest(s.Ctx, "ACM-1", "acme-api")
	s.Require().NoError(err)
	s.Equal("bbb", latest.SHA)
}
