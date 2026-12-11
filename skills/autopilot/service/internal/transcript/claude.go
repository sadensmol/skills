// Package transcript reads the stored conversations of Claude Code and OpenCode.
package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// tailBytes bounds the read of a transcript: the newest usage is near its end.
const tailBytes = 4 << 20

type claudeRecord struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	Sidechain bool   `json:"isSidechain"`
	Message   struct {
		Usage struct {
			Input       int `json:"input_tokens"`
			CacheCreate int `json:"cache_creation_input_tokens"`
			CacheRead   int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// ClaudeTokens is the context size of a Claude Code session: the input of its newest turn since its last compaction.
// It is 0 for a session with no transcript or no turn yet.
func ClaudeTokens(projects, session string) (int, error) {
	if session == "" {
		return 0, nil
	}
	found, err := filepath.Glob(filepath.Join(projects, "*", fmt.Sprintf("%s.jsonl", session)))
	if err != nil {
		return 0, fmt.Errorf("cannot look for the transcript of session %s: %w", session, err)
	}
	if len(found) == 0 {
		return 0, nil
	}
	f, err := os.Open(found[0])
	if err != nil {
		return 0, fmt.Errorf("cannot open the transcript of session %s: %w", session, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("cannot read the size of %s: %w", found[0], err)
	}
	if _, err := f.Seek(max(0, info.Size()-tailBytes), io.SeekStart); err != nil {
		return 0, fmt.Errorf("cannot read the end of %s: %w", found[0], err)
	}
	tokens := 0
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var r claudeRecord
			// the first line of the tail, and one that is still being written, can be cut
			if json.Unmarshal(line, &r) == nil {
				usage := r.Message.Usage
				switch size := usage.Input + usage.CacheCreate + usage.CacheRead; {
				case r.Type == "system" && r.Subtype == "compact_boundary":
					tokens = 0
				case r.Type == "assistant" && !r.Sidechain && size > 0:
					tokens = size
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return tokens, nil
		}
		if err != nil {
			return 0, fmt.Errorf("cannot read %s: %w", found[0], err)
		}
	}
}
