package repository

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sadensmol/autopilot/internal/domain"
)

type DocumentReview struct {
	dir string
	mu sync.Mutex
}

func NewDocumentReview(dir string) *DocumentReview {
	return &DocumentReview{dir: dir}
}

func (s *DocumentReview) currentPath(key domain.IssueKey, repo string) string {
	return filepath.Join(s.dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(fmt.Sprintf("%s/%s", key, repo)))))
}

func (s *DocumentReview) Current(key domain.IssueKey, repo string) (domain.DocumentReview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readDocumentReview(s.currentPath(key, repo))
}

func readDocumentReview(path string) (domain.DocumentReview, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return domain.DocumentReview{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.DocumentReview{}, fmt.Errorf("cannot read document review: %w", err)
	}
	var r domain.DocumentReview
	if err := json.Unmarshal(body, &r); err != nil {
		return domain.DocumentReview{}, fmt.Errorf("cannot decode document review: %w", err)
	}
	return r, nil
}

func (s *DocumentReview) Save(r domain.DocumentReview, begin bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("cannot encode document review: %w", err)
	}
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return fmt.Errorf("cannot create document review folder: %w", err)
	}
	paths := []string{filepath.Join(r.Dir, "review.json")}
	current, err := readDocumentReview(s.currentPath(r.IssueKey, r.Repo))
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if begin || current.ID == r.ID {
		paths = append(paths, s.currentPath(r.IssueKey, r.Repo))
	}
	for _, path := range paths {
		tmp := fmt.Sprintf("%s.tmp", path)
		if err := os.WriteFile(tmp, body, 0o600); err != nil {
			return fmt.Errorf("cannot write document review: %w", err)
		}
		if err := os.Rename(tmp, path); err != nil {
			return fmt.Errorf("cannot save document review: %w", err)
		}
	}
	return nil
}

// Find reads the review with this id.
func (s *DocumentReview) Find(id string) (domain.DocumentReview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readDocumentReview(filepath.Join(s.dir, id, "review.json"))
}

func (s *DocumentReview) Undelivered() ([]domain.DocumentReview, error) {
	records, err := s.All()
	if err != nil {
		return nil, err
	}
	var undelivered []domain.DocumentReview
	for _, r := range records {
		if !r.Delivered || !r.StatusReported {
			undelivered = append(undelivered, r)
		}
	}
	return undelivered, nil
}

func (s *DocumentReview) All() ([]domain.DocumentReview, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot list document reviews: %w", err)
	}
	var records []domain.DocumentReview
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		r, err := readDocumentReview(filepath.Join(s.dir, entry.Name(), "review.json"))
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, nil
}
