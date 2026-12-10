package tests

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// inboxLines reads the lines that wait in the inbox of the run session whose run base is base.
func inboxLines(t *testing.T, base string) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(base, "run", "inbox.md"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(body), "\n"), "\n")
}
