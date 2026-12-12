package repository

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/sadensmol/autopilot/internal/domain"
)

var postDeployID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type PostDeploy struct { dir string; mu sync.Mutex }

func NewPostDeploy(dir string) *PostDeploy { return &PostDeploy{dir: dir} }

func (s *PostDeploy) Read(id string) (domain.PostDeploy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !postDeployID.MatchString(id) { return domain.PostDeploy{}, errors.New("invalid post-deploy handoff ID") }
	return readPostDeploy(filepath.Join(s.dir, fmt.Sprintf("%s.json", id)))
}

func readPostDeploy(path string) (domain.PostDeploy, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) { return domain.PostDeploy{}, domain.ErrNotFound }
	if err != nil { return domain.PostDeploy{}, fmt.Errorf("cannot read post-deploy handoff: %w", err) }
	var event domain.PostDeploy
	if err := json.Unmarshal(body, &event); err != nil { return domain.PostDeploy{}, fmt.Errorf("cannot decode post-deploy handoff: %w", err) }
	return event, nil
}

func (s *PostDeploy) Save(event domain.PostDeploy) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !postDeployID.MatchString(event.ID) { return errors.New("invalid post-deploy handoff ID") }
	if err := os.MkdirAll(s.dir, 0o700); err != nil { return fmt.Errorf("cannot create post-deploy outbox: %w", err) }
	body, err := json.Marshal(event)
	if err != nil { return fmt.Errorf("cannot encode post-deploy handoff: %w", err) }
	path := filepath.Join(s.dir, fmt.Sprintf("%s.json", event.ID))
	tmp := fmt.Sprintf("%s.tmp", path)
	if err := os.WriteFile(tmp, body, 0o600); err != nil { return fmt.Errorf("cannot write post-deploy handoff: %w", err) }
	if err := os.Rename(tmp, path); err != nil { return fmt.Errorf("cannot save post-deploy handoff: %w", err) }
	return nil
}

func (s *PostDeploy) List() ([]domain.PostDeploy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) { return []domain.PostDeploy{}, nil }
	if err != nil { return nil, fmt.Errorf("cannot list post-deploy outbox: %w", err) }
	result := []domain.PostDeploy{}
	for _, entry := range entries {
		if !postDeployID.MatchString(strings.TrimSuffix(entry.Name(), ".json")) || !strings.HasSuffix(entry.Name(), ".json") { continue }
		event, err := readPostDeploy(filepath.Join(s.dir, entry.Name()))
		if err != nil { return nil, err }
		result = append(result, event)
	}
	return result, nil
}
