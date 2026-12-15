package testslot

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

func (s *Store) attemptPath(slot domain.TestSlot) string {
	source := []byte(fmt.Sprintf("%q/%q/%q/%q", slot.Workspace, slot.CardChannel, slot.ThreadTS, slot.Repo))
	return filepath.Join(s.dir, fmt.Sprintf("test-attempt-%x.json", sha256.Sum256(source)))
}

func (s *Store) readAttempt(source domain.TestSlot) (domain.TestAttempt, bool, error) {
	raw, err := os.ReadFile(s.attemptPath(source))
	if errors.Is(err, os.ErrNotExist) { return domain.TestAttempt{}, false, nil }
	if err != nil { return domain.TestAttempt{}, false, fmt.Errorf("cannot read the owner-test attempt: %w", err) }
	var a domain.TestAttempt
	if err := json.Unmarshal(raw, &a); err != nil { return a, false, fmt.Errorf("cannot decode the owner-test attempt: %w", err) }
	if a.Slot.AttemptID == "" || a.Slot.At.IsZero() || a.Slot.Workspace != source.Workspace || a.Slot.CardChannel != source.CardChannel ||
		a.Slot.ThreadTS != source.ThreadTS || a.Slot.Repo != source.Repo || a.Slot.IssueKey != "" {
		return a, false, errors.New("owner-test attempt source or original start is invalid")
	}
	switch a.State {
	case domain.TestAttemptStarting, domain.TestAttemptReady, domain.TestAttemptFailed, domain.TestAttemptUserStopped, domain.TestAttemptExpired:
	default:
		return a, false, errors.New("owner-test attempt state is invalid")
	}
	return a, true, nil
}

func (s *Store) writeAttempt(a domain.TestAttempt) error {
	if a.Slot.AttemptID == "" || a.Slot.Workspace == "" || a.Slot.CardChannel == "" || a.Slot.ThreadTS == "" || a.Slot.Repo == "" || a.Slot.At.IsZero() || a.Slot.IssueKey != "" {
		return errors.New("owner-test attempt requires its actual identity, source and original start")
	}
	raw, err := json.Marshal(a)
	if err != nil { return fmt.Errorf("cannot encode the owner-test attempt: %w", err) }
	file, err := os.CreateTemp(s.dir, ".test-attempt-*")
	if err != nil { return fmt.Errorf("cannot create the owner-test attempt: %w", err) }
	defer os.Remove(file.Name()) //nolint:errcheck // the rename removes the temporary name on success
	if _, err := file.Write(raw); err != nil {
		file.Close() //nolint:errcheck // the write error is the cause
		return fmt.Errorf("cannot write the owner-test attempt: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close() //nolint:errcheck // the sync error is the cause
		return fmt.Errorf("cannot sync the owner-test attempt: %w", err)
	}
	if err := file.Close(); err != nil { return fmt.Errorf("cannot close the owner-test attempt: %w", err) }
	if err := os.Rename(file.Name(), s.attemptPath(a.Slot)); err != nil { return fmt.Errorf("cannot replace the owner-test attempt: %w", err) }
	dir, err := os.Open(s.dir)
	if err != nil { return fmt.Errorf("cannot open the attempt directory for sync: %w", err) }
	defer dir.Close() //nolint:errcheck // no file data is written through the directory handle
	if err := dir.Sync(); err != nil { return fmt.Errorf("cannot sync the owner-test attempt directory: %w", err) }
	return nil
}

func (s *Store) Attempt(source domain.TestSlot) (domain.TestAttempt, bool, error) {
	var a domain.TestAttempt
	var found bool
	err := s.locked(func() error {
		var err error
		a, found, err = s.readAttempt(source)
		return err
	})
	return a, found, err
}

func (s *Store) SetAttemptState(slot domain.TestSlot, state domain.TestAttemptState) error {
	if slot.AttemptID == "" { return nil }
	return s.locked(func() error {
		a, found, err := s.readAttempt(slot)
		if err != nil { return err }
		if !found || a.Slot.AttemptID != slot.AttemptID || !a.Slot.At.Equal(slot.At) {
			return errors.New("stale owner-test attempt cannot change lifecycle state")
		}
		if a.State == domain.TestAttemptExpired && state != domain.TestAttemptExpired ||
			a.State == domain.TestAttemptUserStopped && state != domain.TestAttemptUserStopped && state != domain.TestAttemptExpired ||
			a.State == domain.TestAttemptFailed && (state == domain.TestAttemptReady || state == domain.TestAttemptStarting) {
			return errors.New("terminal owner-test state cannot be resurrected")
		}
		switch state {
		case domain.TestAttemptStarting, domain.TestAttemptReady, domain.TestAttemptFailed, domain.TestAttemptUserStopped, domain.TestAttemptExpired:
		default:
			return errors.New("unknown owner-test attempt state")
		}
		a.State = state
		return s.writeAttempt(a)
	})
}

func (s *Store) RetryClaim(source domain.TestSlot, now time.Time) (domain.TestSlot, bool, error) {
	var slot domain.TestSlot
	claimed := false
	if !source.At.IsZero() || source.AttemptID != "" || source.IssueKey != "" { return slot, false, errors.New("retry does not accept caller attempt identity or start time") }
	err := s.locked(func() error {
		a, found, err := s.readAttempt(source)
		if err != nil { return err }
		if !found { return errors.New("no trusted original owner-test attempt exists") }
		if a.Slot.Expired(now) {
			if a.State != domain.TestAttemptUserStopped && a.State != domain.TestAttemptExpired {
				a.State = domain.TestAttemptExpired
				if err := s.writeAttempt(a); err != nil { return err }
			}
			return errors.New("the original owner-test deadline has expired")
		}
		current, held, err := s.read()
		if err != nil { return err }
		if held {
			if current.AttemptID == a.Slot.AttemptID && current.At.Equal(a.Slot.At) && current.CardChannel == source.CardChannel && a.Retried &&
				(a.State == domain.TestAttemptStarting || a.State == domain.TestAttemptReady) {
				slot = current
				return nil
			}
			return errors.New("another test or incomplete cleanup holds the device; retry cannot replace it")
		}
		if a.State != domain.TestAttemptFailed { return errors.New("only an actually FAILED owner-test attempt can be retried") }
		previous := a
		slot = a.Slot
		slot.Dir, slot.Stop = source.Dir, source.Stop
		slot.CardTS, slot.SHA, slot.Repeats = "", "", nil
		a.Slot, a.State, a.Retried = slot, domain.TestAttemptStarting, true
		if err := s.writeAttempt(a); err != nil { return err }
		if err := s.write(slot); err != nil {
			if rollback := s.writeAttempt(previous); rollback != nil { return fmt.Errorf("retry slot write failed and its attempt remains guarded: %w", rollback) }
			return fmt.Errorf("cannot claim the retry slot: %w", err)
		}
		claimed = true
		return nil
	})
	return slot, claimed, err
}

func (s *Store) CancelAttempts(source domain.TestSlot) (bool, error) {
	changed := false
	err := s.locked(func() error {
		paths, err := filepath.Glob(filepath.Join(s.dir, "test-attempt-*.json"))
		if err != nil { return fmt.Errorf("cannot list owner-test attempts: %w", err) }
		for _, path := range paths {
			raw, err := os.ReadFile(path)
			if err != nil { return fmt.Errorf("cannot read owner-test cancellation state: %w", err) }
			var a domain.TestAttempt
			if err := json.Unmarshal(raw, &a); err != nil { return fmt.Errorf("cannot decode owner-test cancellation state: %w", err) }
			if a.Slot.Workspace != source.Workspace || source.CardChannel != "" && a.Slot.CardChannel != source.CardChannel ||
				source.ThreadTS != "" && a.Slot.ThreadTS != source.ThreadTS || source.Repo != "" && a.Slot.Repo != source.Repo {
				continue
			}
			if a.State != domain.TestAttemptFailed { continue }
			a.State = domain.TestAttemptUserStopped
			if err := s.writeAttempt(a); err != nil { return err }
			changed = true
		}
		return nil
	})
	return changed, err
}
