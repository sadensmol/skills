package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"
)

const openCodeTimeout = time.Minute

type openCodeSession struct {
	ID        string `json:"id"`
	Updated   int64  `json:"updated"`
	Directory string `json:"directory"`
}

// OpenCodeSession is the id of the newest OpenCode session that runs in dir; empty when there is none.
func OpenCodeSession(ctx context.Context, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, openCodeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "opencode", "session", "list", "--format", "json")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("opencode session list failed: %w: %s", err, exit.Stderr)
		}
		return "", fmt.Errorf("opencode session list failed: %w", err)
	}
	// a folder with no session yet prints nothing
	if len(out) == 0 {
		return "", nil
	}
	var sessions []openCodeSession
	if err := json.Unmarshal(out, &sessions); err != nil {
		return "", fmt.Errorf("cannot read the OpenCode sessions: %w", err)
	}
	want := realPath(dir)
	var newest openCodeSession
	for _, s := range sessions {
		if realPath(s.Directory) == want && s.Updated > newest.Updated {
			newest = s
		}
	}
	return newest.ID, nil
}

func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}
