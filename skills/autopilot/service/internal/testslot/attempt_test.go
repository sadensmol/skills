package testslot_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/testslot"
)

func failedAttempt(t *testing.T) (string, domain.TestSlot) {
	t.Helper()
	dir := t.TempDir()
	slot := domain.TestSlot{Workspace: "workspace", CardChannel: "channel", ThreadTS: "1700000000.000001", Repo: "app",
		AttemptID: "original-attempt", At: time.Date(2026, 1, 1, 0, 0, 0, 123, time.UTC), Dir: "checkout", Stop: "stop"}
	store := testslot.New(dir)
	_, claimed, err := store.Claim(slot)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, store.SetAttemptState(slot, domain.TestAttemptFailed))
	require.NoError(t, store.Release(slot.Workspace, slot.IssueKey, slot.Repo))
	return dir, slot
}

func retrySource(slot domain.TestSlot) domain.TestSlot {
	slot.At, slot.AttemptID = time.Time{}, ""
	return slot
}

func TestAttemptRetryClaimIsAtomicAndSurvivesStoreReopen(t *testing.T) {
	t.Parallel()
	dir, original := failedAttempt(t)
	var claimed atomic.Int32
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			slot, won, err := testslot.New(dir).RetryClaim(retrySource(original), original.At.Add(time.Minute))
			if err == nil && (!original.At.Equal(slot.At) || slot.AttemptID != original.AttemptID) { err = fmt.Errorf("retry changed immutable attempt identity") }
			results <- err
			if won { claimed.Add(1) }
		})
	}
	wg.Wait()
	for range 2 { require.NoError(t, <-results) }
	require.Equal(t, int32(1), claimed.Load())
	a, found, err := testslot.New(dir).Attempt(original)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, a.Retried)
	require.Equal(t, domain.TestAttemptStarting, a.State)
}

func TestAttemptRetryRejectsForgedSourceAndCallerTime(t *testing.T) {
	t.Parallel()
	dir, original := failedAttempt(t)
	for _, mutation := range []func(*domain.TestSlot){
		func(s *domain.TestSlot) { s.Workspace = "other" },
		func(s *domain.TestSlot) { s.CardChannel = "other" },
		func(s *domain.TestSlot) { s.ThreadTS = "1700000000.000002" },
		func(s *domain.TestSlot) { s.Repo = "other" },
		func(s *domain.TestSlot) { s.At = original.At.Add(time.Minute) },
		func(s *domain.TestSlot) { s.AttemptID = original.AttemptID },
	} {
		source := retrySource(original)
		mutation(&source)
		_, claimed, err := testslot.New(dir).RetryClaim(source, original.At.Add(time.Minute))
		require.Error(t, err)
		require.False(t, claimed)
	}
}

func TestAttemptUserStopAndOriginalExpiryAreDurable(t *testing.T) {
	t.Parallel()
	for _, stop := range []bool{false, true} {
		dir, original := failedAttempt(t)
		now := original.At.Add(time.Hour)
		want := domain.TestAttemptExpired
		if stop {
			changed, err := testslot.New(dir).CancelAttempts(original)
			require.NoError(t, err)
			require.True(t, changed)
			now = original.At.Add(time.Minute)
			want = domain.TestAttemptUserStopped
		}
		_, claimed, err := testslot.New(dir).RetryClaim(retrySource(original), now)
		require.Error(t, err)
		require.False(t, claimed)
		a, found, err := testslot.New(dir).Attempt(original)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, want, a.State)
		require.Equal(t, original.At, a.Slot.At)
	}
}

func TestAttemptReadyCannotBecomeRetryAndSlotCannotLoseTerminalState(t *testing.T) {
	t.Parallel()
	dir, original := failedAttempt(t)
	store := testslot.New(dir)
	slot, _, err := store.RetryClaim(retrySource(original), original.At.Add(time.Minute))
	require.NoError(t, err)
	require.NoError(t, store.SetAttemptState(slot, domain.TestAttemptReady))
	require.Error(t, store.Release(slot.Workspace, slot.IssueKey, slot.Repo))
	require.NoError(t, store.SetAttemptState(slot, domain.TestAttemptUserStopped))
	require.Error(t, store.SetAttemptState(slot, domain.TestAttemptReady))
	require.NoError(t, store.Release(slot.Workspace, slot.IssueKey, slot.Repo))
	_, _, err = testslot.New(dir).RetryClaim(retrySource(original), original.At.Add(2*time.Minute))
	require.Error(t, err)
}

func TestAttemptSaveCannotRenewStartOrChangeSource(t *testing.T) {
	t.Parallel()
	dir, original := failedAttempt(t)
	store := testslot.New(dir)
	slot, _, err := store.RetryClaim(retrySource(original), original.At.Add(time.Minute))
	require.NoError(t, err)
	later := slot
	later.At = original.At.Add(20*time.Minute)
	require.NoError(t, store.Save(later))
	current, _, err := store.Current()
	require.NoError(t, err)
	require.Equal(t, original.At, current.At)
	current.AttemptID = "forged"
	require.Error(t, store.Save(current))
	current = slot
	current.CardChannel = "other"
	require.Error(t, store.Save(current))
}

func TestLegacySlotCannotInventRetryHistory(t *testing.T) {
	t.Parallel()
	store := testslot.New(t.TempDir())
	slot := domain.TestSlot{Workspace: "workspace", CardChannel: "channel", ThreadTS: "1700000000.000001", Repo: "app", At: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	_, _, err := store.Claim(slot)
	require.NoError(t, err)
	require.NoError(t, store.Release(slot.Workspace, slot.IssueKey, slot.Repo))
	_, claimed, err := store.RetryClaim(retrySource(slot), slot.At.Add(time.Minute))
	require.Error(t, err)
	require.False(t, claimed)
}
