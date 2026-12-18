package tests

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/sadensmol/autopilot/internal/repository"
)

var (
	migratedDBOnce  sync.Once
	migratedDBBytes []byte
	migratedDBErr   error
)

func loadMigratedDB() ([]byte, error) {
	migratedDBOnce.Do(func() {
		dir, err := os.MkdirTemp("", "autopilot-test-db-*")
		if err != nil {
			migratedDBErr = err
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, repository.DBFileName)
		db, err := repository.Open(context.Background(), path)
		if err != nil {
			migratedDBErr = err
			return
		}
		_, execErr := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE); PRAGMA journal_mode = DELETE;`)
		closeErr := db.Close()
		if execErr != nil {
			migratedDBErr = execErr
			return
		}
		if closeErr != nil {
			migratedDBErr = closeErr
			return
		}
		migratedDBBytes, migratedDBErr = os.ReadFile(path)
	})
	return migratedDBBytes, migratedDBErr
}

var StartTime = time.Date(2026, 11, 14, 5, 0, 0, 0, time.UTC)

type Clock struct {
	now time.Time
}

func (c *Clock) Now() time.Time {
	return c.now
}

func (c *Clock) Set(t time.Time) {
	c.now = t
}

func (c *Clock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
}

// Suite gives every integration test a clock and a fresh temp database.
type Suite struct {
	suite.Suite
	Ctx    context.Context
	Clock  *Clock
	DBPath string
	DB     *sql.DB
}

func (s *Suite) SetupTest() {
	s.Ctx = context.Background()
	s.Clock = &Clock{now: StartTime}
	s.DBPath = filepath.Join(s.T().TempDir(), repository.DBFileName)
	tmpl, err := loadMigratedDB()
	s.Require().NoError(err)
	s.Require().NoError(os.WriteFile(s.DBPath, tmpl, 0o600))
	db, err := repository.Open(s.Ctx, s.DBPath)
	s.Require().NoError(err)
	_, err = db.ExecContext(s.Ctx, `PRAGMA synchronous = OFF;`)
	s.Require().NoError(err)
	s.DB = db
}

func (s *Suite) TearDownTest() {
	s.Require().NoError(s.DB.Close())
}

func (s *Suite) CountRows(table string) int {
	var n int
	s.Require().NoError(s.DB.QueryRowContext(s.Ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", table)).Scan(&n))
	return n
}
