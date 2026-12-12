package repository

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
)

type ManualPolicy struct {
	dir string
}

func NewManualPolicy(dir string) *ManualPolicy {
	return &ManualPolicy{dir: dir}
}

func (s *ManualPolicy) Save(audit domain.ManualPolicyAudit) (string, error) {
	if raw, err := hex.DecodeString(audit.Receipt); err != nil || len(raw) != 32 {
		return "", errors.New("invalid manual policy audit receipt")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create private manual policy audit folder: %w", err)
	}
	path := filepath.Join(s.dir, fmt.Sprintf("%s.json", audit.Receipt))
	body, err := json.Marshal(audit)
	if err != nil {
		return "", fmt.Errorf("cannot encode manual policy audit: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		existingRaw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("cannot read existing manual policy audit: %w", err)
		}
		var existing domain.ManualPolicyAudit
		if err := json.Unmarshal(existingRaw, &existing); err != nil {
			return "", fmt.Errorf("cannot verify existing manual policy audit: %w", err)
		}
		existing.CreatedAt = audit.CreatedAt
		existingBody, err := json.Marshal(existing)
		if err != nil {
			return "", fmt.Errorf("cannot compare existing manual policy audit: %w", err)
		}
		if !bytes.Equal(existingBody, body) {
			return "", errors.New("manual policy audit already exists with different contents")
		}
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot create immutable manual policy audit: %w", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			log.Error().Err(err).Msg("cannot close the manual policy audit file")
		}
	}()
	if _, err := f.Write(body); err != nil {
		return "", fmt.Errorf("cannot write manual policy audit: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", fmt.Errorf("cannot sync manual policy audit before checkpoint update: %w", err)
	}
	return path, nil
}
