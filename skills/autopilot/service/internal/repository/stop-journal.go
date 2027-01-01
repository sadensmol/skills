package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
)

type StopJournal struct {
	dir string
}

const stopPrefix = "run-stops-"

var stopRunKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*-[0-9]+$`)

type stopRecord struct {
	RunKey    domain.IssueKey          `json:"run_key"`
	Processes []domain.ProcessIdentity `json:"processes"`
}

func NewStopJournal(dir string) *StopJournal {
	return &StopJournal{dir: dir}
}

func (j *StopJournal) RunsWithStops(ctx context.Context) ([]domain.IssueKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, fmt.Errorf("cannot list stop records: %w", err)
	}
	keys := []domain.IssueKey{}
	for _, entry := range entries {
		name, hasPrefix := strings.CutPrefix(entry.Name(), stopPrefix)
		key, hasSuffix := strings.CutSuffix(name, ".json")
		if hasPrefix && hasSuffix && stopRunKey.MatchString(key) {
			keys = append(keys, domain.IssueKey(key))
		}
	}
	return keys, nil
}

func (j *StopJournal) LoadStops(ctx context.Context, key domain.IssueKey) ([]domain.ProcessIdentity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !stopRunKey.MatchString(string(key)) {
		return nil, fmt.Errorf("invalid stop record key %q", key)
	}
	path := j.path(key)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return []domain.ProcessIdentity{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot check stop record of %s: %w", key, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("stop record of %s is not a private regular file", key)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read stop record of %s: %w", key, err)
	}
	var record stopRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("cannot decode stop record of %s: %w", key, err)
	}
	if record.RunKey != key {
		return nil, fmt.Errorf("stop record of %s belongs to another run", key)
	}
	if err := record.validate(); err != nil {
		return nil, err
	}
	return record.Processes, nil
}

func (j *StopJournal) SaveStops(ctx context.Context, key domain.IssueKey, identities []domain.ProcessIdentity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !stopRunKey.MatchString(string(key)) {
		return fmt.Errorf("invalid stop record key %q", key)
	}
	if len(identities) == 0 {
		if err := os.Remove(j.path(key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("cannot remove stop record of %s: %w", key, err)
		}
	} else {
		record := stopRecord{RunKey: key, Processes: identities}
		if err := record.validate(); err != nil {
			return err
		}
		if err := j.replace(record); err != nil {
			return fmt.Errorf("cannot save stop record of %s: %w", key, err)
		}
	}
	dir, err := os.Open(j.dir)
	if err != nil {
		return fmt.Errorf("cannot open stop journal directory: %w", err)
	}
	defer dir.Close() //nolint:errcheck // no data is written through this handle
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("cannot sync stop journal directory: %w", err)
	}
	return nil
}

func (j *StopJournal) path(key domain.IssueKey) string {
	return filepath.Join(j.dir, fmt.Sprintf("%s%s.json", stopPrefix, key))
}

func (r stopRecord) validate() error {
	seen := map[domain.ProcessIdentity]bool{}
	for _, id := range r.Processes {
		if !id.Valid() || seen[id] {
			return fmt.Errorf("stop record of %s contains an invalid or duplicate process identity", r.RunKey)
		}
		seen[id] = true
	}
	return nil
}

func (j *StopJournal) replace(record stopRecord) error {
	temp, err := os.CreateTemp(j.dir, ".run-stops-*")
	if err != nil {
		return fmt.Errorf("cannot create stop record: %w", err)
	}
	defer os.Remove(temp.Name()) //nolint:errcheck // successful rename removes the temporary name
	writeErr := json.NewEncoder(temp).Encode(record)
	if writeErr == nil {
		writeErr = temp.Sync()
	}
	closeErr := temp.Close()
	if writeErr != nil {
		return fmt.Errorf("cannot persist stop record: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("cannot close stop record: %w", closeErr)
	}
	if err := os.Rename(temp.Name(), j.path(record.RunKey)); err != nil {
		return fmt.Errorf("cannot replace stop record: %w", err)
	}
	return nil
}
