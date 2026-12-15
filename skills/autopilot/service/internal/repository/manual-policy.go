package repository

import (
	"bytes"
	"crypto/sha256"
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

func (s *ManualPolicy) Load(receipt string) (domain.ManualPolicyAudit, error) {
	if raw, err := hex.DecodeString(receipt); err != nil || len(raw) != 32 { return domain.ManualPolicyAudit{}, errors.New("invalid scope audit receipt") }
	body, err := os.ReadFile(filepath.Join(s.dir, fmt.Sprintf("%s.json", receipt)))
	if err != nil { return domain.ManualPolicyAudit{}, fmt.Errorf("cannot read immutable scope preview: %w", err) }
	var audit domain.ManualPolicyAudit
	if err := json.Unmarshal(body, &audit); err != nil { return domain.ManualPolicyAudit{}, fmt.Errorf("cannot decode scope preview: %w", err) }
	if audit.Receipt != receipt { return domain.ManualPolicyAudit{}, errors.New("scope preview receipt mismatch") }
	change, err := json.Marshal(audit.Change)
	if err != nil { return domain.ManualPolicyAudit{}, fmt.Errorf("cannot verify scope preview binding: %w", err) }
	if fmt.Sprintf("%x", sha256.Sum256(change)) != receipt { return domain.ManualPolicyAudit{}, errors.New("scope preview contents do not match their receipt") }
	return audit, nil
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
