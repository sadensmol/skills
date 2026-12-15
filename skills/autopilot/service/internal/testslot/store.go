// Package testslot keeps the one test slot of a device in a file that every autopilot service of the device
// shares, so the services start one PR stack at a time.
package testslot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	slotFile = "test-slot.json"
	lockFile = "test-slot.lock"
)

// Store keeps the slot in dir; an flock on a file next to it orders the services.
type Store struct {
	dir string
}

func New(dir string) *Store {
	return &Store{dir: dir}
}

// Claim takes the slot when it is free. When it is taken, it returns the holder and false.
func (s *Store) Claim(slot domain.TestSlot) (domain.TestSlot, bool, error) {
	var holder domain.TestSlot
	claimed := false
	err := s.locked(func() error {
		current, ok, err := s.read()
		if err != nil || ok {
			holder = current
			return err
		}
		if slot.AttemptID != "" {
			if err := s.writeAttempt(domain.TestAttempt{Slot: slot, State: domain.TestAttemptStarting}); err != nil { return err }
		}
		if err := s.write(slot); err != nil {
			return err
		}
		holder, claimed = slot, true
		return nil
	})
	return holder, claimed, err
}

func (s *Store) write(slot domain.TestSlot) error {
	raw, err := json.Marshal(slot)
	if err != nil {
		return fmt.Errorf("cannot encode the test slot: %w", err)
	}
	tmp := filepath.Join(s.dir, fmt.Sprintf("%s.tmp", slotFile))
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("cannot write the test slot: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, slotFile)); err != nil {
		return fmt.Errorf("cannot write the test slot: %w", err)
	}
	return nil
}

// Save writes slot over the holder when the holder is the same test; any other holder, or a free slot, stays.
func (s *Store) Save(slot domain.TestSlot) error {
	return s.locked(func() error {
		current, ok, err := s.read()
		if err != nil || !ok || !current.SameTest(slot) {
			return err
		}
		slot.At = current.At
		if current.AttemptID != "" {
			if slot.AttemptID != "" && slot.AttemptID != current.AttemptID || slot.CardChannel != current.CardChannel {
				return errors.New("cannot change an owner-test attempt identity or source")
			}
			slot.AttemptID = current.AttemptID
		}
		return s.write(slot)
	})
}

// Current returns the holder of the slot, and false when the slot is free.
func (s *Store) Current() (domain.TestSlot, bool, error) {
	var holder domain.TestSlot
	var ok bool
	err := s.locked(func() error {
		var err error
		holder, ok, err = s.read()
		return err
	})
	return holder, ok, err
}

// Release frees the slot when it holds the test of the repo of a run in the workspace; any other holder stays.
func (s *Store) Release(workspace string, key domain.IssueKey, repo string) error {
	return s.locked(func() error {
		current, ok, err := s.read()
		if err != nil || !ok || !current.Of(workspace, key, repo) {
			return err
		}
		if current.AttemptID != "" {
			a, found, err := s.readAttempt(current)
			if err != nil { return err }
			if !found || a.Slot.AttemptID != current.AttemptID || (a.State != domain.TestAttemptFailed && a.State != domain.TestAttemptUserStopped && a.State != domain.TestAttemptExpired) {
				return errors.New("owner-test terminal state must persist before releasing its slot")
			}
		}
		if err := os.Remove(filepath.Join(s.dir, slotFile)); err != nil {
			return fmt.Errorf("cannot free the test slot: %w", err)
		}
		return nil
	})
}

func (s *Store) read() (domain.TestSlot, bool, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, slotFile))
	if errors.Is(err, fs.ErrNotExist) {
		return domain.TestSlot{}, false, nil
	}
	if err != nil {
		return domain.TestSlot{}, false, fmt.Errorf("cannot read the test slot: %w", err)
	}
	var slot domain.TestSlot
	type storedSlot domain.TestSlot
	decoded := struct {
		*storedSlot
		At json.RawMessage
	}{storedSlot: (*storedSlot)(&slot)}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return domain.TestSlot{}, false, fmt.Errorf("cannot decode the test slot %s: %w", filepath.Join(s.dir, slotFile), err)
	}
	if len(decoded.At) != 0 {
		if err := json.Unmarshal(decoded.At, &slot.At); err != nil {
			slot.At = time.Time{}
		}
	}
	return slot, true, nil
}

func (s *Store) locked(fn func() error) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("cannot make the test slot folder %s: %w", s.dir, err)
	}
	f, err := os.OpenFile(filepath.Join(s.dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("cannot open the test slot lock: %w", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("cannot lock the test slot: %w", err)
	}
	return fn()
}
