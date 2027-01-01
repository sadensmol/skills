package repository_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/repository"
)

func TestStopJournalRejectsRecordsWithoutTrustedOwnership(t *testing.T) {
	t.Parallel()
	const valid = `{"run_key":"ABC-1","processes":[{"pid":151,"start_ticks":25,"boot_id":"boot-a","pid_namespace":7}]}`
	for _, tc := range []struct {
		name string
		body string
		mode os.FileMode
		link bool
		want string
	}{
		{name: "OtherRun", body: `{"run_key":"ABC-2","processes":[]}`, mode: 0o600, want: "belongs to another run"},
		{name: "IncompleteIdentity", body: `{"run_key":"ABC-1","processes":[{"pid":151}]}`, mode: 0o600, want: "invalid or duplicate"},
		{name: "SharedFile", body: valid, mode: 0o644, want: "not a private regular file"},
		{name: "Symlink", body: valid, mode: 0o600, link: true, want: "not a private regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "run-stops-ABC-1.json")
			if tc.link {
				target := filepath.Join(dir, "other.json")
				require.NoError(t, os.WriteFile(target, []byte(tc.body), tc.mode))
				require.NoError(t, os.Symlink(target, path))
			} else {
				require.NoError(t, os.WriteFile(path, []byte(tc.body), tc.mode))
				require.NoError(t, os.Chmod(path, tc.mode))
			}

			got, err := repository.NewStopJournal(dir).LoadStops(t.Context(), "ABC-1")

			require.ErrorContains(t, err, tc.want)
			require.Empty(t, got)
			contents, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(contents))
		})
	}
}

func TestStopJournalRejectsInvalidWritesWithoutReplacingRecoveryEvidence(t *testing.T) {
	t.Parallel()
	const key = domain.IssueKey("ABC-1")
	dir := t.TempDir()
	ctx := t.Context()
	journal := repository.NewStopJournal(dir)
	id := domain.ProcessIdentity{PID: 151, BootID: "boot-a", PIDNamespace: 7, StartTicks: 25}
	require.NoError(t, journal.SaveStops(ctx, key, []domain.ProcessIdentity{id}))

	require.ErrorContains(t, journal.SaveStops(ctx, key, []domain.ProcessIdentity{id, id}), "invalid or duplicate")
	require.ErrorContains(t, journal.SaveStops(ctx, "../ABC-2", []domain.ProcessIdentity{id}), "invalid stop record key")
	_, err := journal.LoadStops(ctx, "../ABC-2")
	require.ErrorContains(t, err, "invalid stop record key")

	reopened := repository.NewStopJournal(dir)
	got, err := reopened.LoadStops(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []domain.ProcessIdentity{id}, got)
	keys, err := reopened.RunsWithStops(ctx)
	require.NoError(t, err)
	require.Equal(t, []domain.IssueKey{key}, keys)
}

func TestStopJournalCanRetryInterruptedReplacement(t *testing.T) {
	t.Parallel()
	const key = domain.IssueKey("ABC-1")
	dir := t.TempDir()
	ctx := t.Context()
	path := filepath.Join(dir, "run-stops-ABC-1.json")
	require.NoError(t, os.Mkdir(path, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "blocker"), []byte("not a stop record"), 0o600))
	journal := repository.NewStopJournal(dir)
	id := domain.ProcessIdentity{PID: 151, BootID: "boot-a", PIDNamespace: 7, StartTicks: 25}

	err := journal.SaveStops(ctx, key, []domain.ProcessIdentity{id})

	var replacement *os.LinkError
	require.True(t, errors.As(err, &replacement))
	require.ErrorContains(t, journal.SaveStops(ctx, key, nil), "cannot remove stop record")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "failed replacement must not leave partial intent files")
	require.NoError(t, os.Remove(filepath.Join(path, "blocker")))
	require.NoError(t, os.Remove(path))
	require.NoError(t, journal.SaveStops(ctx, key, []domain.ProcessIdentity{id}))
	reopened := repository.NewStopJournal(dir)
	got, err := reopened.LoadStops(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []domain.ProcessIdentity{id}, got)
}

func TestStopJournalCancellationDoesNotEraseSavedIntent(t *testing.T) {
	t.Parallel()
	const key = domain.IssueKey("ABC-1")
	dir := t.TempDir()
	ctx := t.Context()
	journal := repository.NewStopJournal(dir)
	id := domain.ProcessIdentity{PID: 151, BootID: "boot-a", PIDNamespace: 7, StartTicks: 25}
	require.NoError(t, journal.SaveStops(ctx, key, []domain.ProcessIdentity{id}))
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	require.ErrorIs(t, journal.SaveStops(canceled, key, nil), context.Canceled)
	_, err := journal.LoadStops(canceled, key)
	require.ErrorIs(t, err, context.Canceled)
	_, err = journal.RunsWithStops(canceled)
	require.ErrorIs(t, err, context.Canceled)

	got, err := repository.NewStopJournal(dir).LoadStops(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []domain.ProcessIdentity{id}, got)
}
