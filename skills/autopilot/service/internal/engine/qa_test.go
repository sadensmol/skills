package engine_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/engine"
)

func TestLoadQATests_MissingFileIsAnError(t *testing.T) {
	_, err := engine.LoadQATests(t.TempDir())
	require.ErrorIs(t, err, engine.ErrQATestsMissing)
}

func TestLoadQATests_ReadsNormalisedFiles(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(`{"files":["./pkg/a_test.go","b_test.go"]}`), 0o644))
	got, err := engine.LoadQATests(base)
	require.NoError(t, err)
	require.Equal(t, []string{"pkg/a_test.go", "b_test.go"}, got)
}

func TestLoadQATests_MalformedFileIsAnError(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte("["), 0o644))
	_, err := engine.LoadQATests(base)
	require.Error(t, err)
}

func TestLoadQATests_RejectsEntriesThatAreNotCleanFilePaths(t *testing.T) {
	bad := []string{"tests/", "tests/**", "pkg/*_test.go", "a//b_test.go", "a/./b_test.go", "../x_test.go", "a/../b_test.go", "/abs/x_test.go", "", ".", "dir/?.go", "dir/[a].go"}
	for _, entry := range bad {
		t.Run(entry, func(t *testing.T) {
			base := t.TempDir()
			require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
			body := fmt.Sprintf(`{"files":[%q]}`, entry)
			require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(body), 0o644))
			_, err := engine.LoadQATests(base)
			require.Error(t, err)
			require.Contains(t, err.Error(), "not a clean repo-relative file path")
		})
	}
}

func TestLoadQATests_RejectsInvalidSupplementaryFiles(t *testing.T) {
	for _, entry := range []string{"tests/", "tests/**", "../x_test.go", "", "./PKG/A_TEST.GO"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			require.NoError(t, os.MkdirAll(engine.RunFolder(base), 0o755))
			body := fmt.Sprintf(`{"files":["pkg/a_test.go"],"supplementary_files":[%q]}`, entry)
			require.NoError(t, os.WriteFile(filepath.Join(engine.RunFolder(base), "qa-tests.json"), []byte(body), 0o644))

			_, err := engine.LoadQATests(base)

			require.Error(t, err)
			if entry == "./PKG/A_TEST.GO" {
				require.Contains(t, err.Error(), "both files and supplementary_files")
			} else {
				require.Contains(t, err.Error(), "not a clean repo-relative file path")
			}
		})
	}
}
