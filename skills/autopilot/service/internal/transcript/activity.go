package transcript

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type Progress struct {
	At   time.Time
	Busy bool
}

type Activity struct {
	ClaudeProjects string
	OpenCodeDB     string
	// AntigravityBrain is the folder of the agy conversations.
	AntigravityBrain string
}

func (a Activity) Progress(ctx context.Context, dir, agent string) (progress Progress, err error) {
	if agent != "" {
		return a.claudeProgress(ctx, agent)
	}
	path, err := a.openCodeStorePath()
	if err != nil {
		return Progress{}, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return Progress{}, nil
	}
	store, err := openOpenCodeStore(ctx, path)
	if err != nil {
		return Progress{}, fmt.Errorf("cannot open OpenCode activity: %w", err)
	}
	defer func() { err = errors.Join(err, store.close()) }()
	workers, err := openCodeWorkers(ctx, store, dir)
	if err != nil {
		return Progress{}, fmt.Errorf("cannot find the OpenCode workers: %w", err)
	}
	calls, err := store.workCalls(ctx, workers)
	if err != nil {
		return Progress{}, fmt.Errorf("cannot read OpenCode worker activity: %w", err)
	}
	for _, call := range calls {
		command, _ := call.inputText("command")
		path, _ := call.inputText("path")
		name, paths := call.Name, []string{path}
		if call.Name == "patch" {
			patch, _ := call.inputText("patchText")
			name, paths = "edit", patchFiles(patch)
		}
		if !slices.ContainsFunc(paths, func(path string) bool { return workTool(name, command, path) }) {
			continue
		}
		at := time.UnixMilli(call.Updated)
		if at.After(progress.At) {
			progress.At = at
		}
		if call.Status == "running" && shellTool(call.Name) {
			progress.Busy = true
		}
	}
	return progress, nil
}

// openCodeWorkers are the sessions of the run in dir: its newest coordinator, the role children that coordinator
// continued from an earlier coordinator of the same run, and the descendants of both in the run folder.
func openCodeWorkers(ctx context.Context, store openCodeStore, dir string) ([]string, error) {
	sessions, err := store.runSessions(ctx, dir)
	if err != nil {
		return nil, err
	}
	byID := map[string]openCodeStoreSession{}
	var coordinator openCodeStoreSession
	for _, session := range sessions {
		byID[session.ID] = session
		if session.Parent == "" && session.Archived == 0 && (session.Created > coordinator.Created || session.Created == coordinator.Created && session.ID > coordinator.ID) {
			coordinator = session
		}
	}
	if coordinator.ID == "" {
		return nil, nil
	}
	workers := []string{coordinator.ID}
	resumes, err := store.workCalls(ctx, workers)
	if err != nil {
		return nil, err
	}
	for _, resumed := range resumes {
		role, _ := resumed.inputText("agent")
		target, _ := resumed.inputText("sessionID")
		child, found := byID[resumed.Child]
		if resumed.Name != "subagent" || !found || target != child.ID || !slices.Contains([]string{"autopilot-builder", "autopilot-qa", "autopilot-reviewer"}, role) ||
			resumed.Created <= 0 || resumed.Created < coordinator.Created ||
			!(resumed.Status == "running" || resumed.Status == "completed" && resumed.Completed >= resumed.Created) {
			continue
		}
		original, found := byID[child.Parent]
		if !found || original.Parent != "" || original.Created >= coordinator.Created {
			continue
		}
		calls, err := store.workCalls(ctx, []string{original.ID})
		if err != nil {
			return nil, err
		}
		var launches []openCodeCall
		for _, call := range calls {
			if resume, _ := call.inputText("sessionID"); call.Name == "subagent" && call.Child == child.ID && resume == "" {
				launches = append(launches, call)
			}
		}
		if len(launches) != 1 {
			continue
		}
		launch := launches[0]
		if launchRole, _ := launch.inputText("agent"); launchRole != role || launch.Status != "completed" || launch.Created <= 0 ||
			launch.Created < original.Created || launch.Completed < launch.Created || launch.Completed > resumed.Created {
			continue
		}
		workers = append(workers, child.ID)
	}
	for i := 0; i < len(workers); i++ {
		for _, session := range sessions {
			if session.Parent == workers[i] && !slices.Contains(workers, session.ID) {
				workers = append(workers, session.ID)
			}
		}
	}
	return workers, nil
}

func shellTool(tool string) bool {
	return tool == "bash" || tool == "Bash" || tool == "shell"
}

// patchFiles are the files that the file headers of an OpenCode patch name.
func patchFiles(patch string) []string {
	var files []string
	for _, line := range strings.Split(patch, "\n") {
		for _, header := range []string{"*** Add File: ", "*** Delete File: ", "*** Update File: ", "*** Move to: "} {
			if file, ok := strings.CutPrefix(strings.TrimSpace(line), header); ok {
				files = append(files, strings.TrimSpace(file))
			}
		}
	}
	return files
}

func workTool(tool, command, path string) bool {
	switch strings.ToLower(tool) {
	case "edit", "write", "multiedit":
		if path == "" || strings.HasPrefix(filepath.ToSlash(path), "run/") || strings.Contains(filepath.ToSlash(path), "/run/") || filepath.Ext(path) == ".log" {
			return false
		}
	case "bash", "shell":
	default:
		return false
	}
	for _, housekeeping := range []string{"inbox.md", "run-log.md", "status.json", "health.json", "supervise.log"} {
		if filepath.Base(path) == housekeeping || strings.Contains(command, housekeeping) {
			return false
		}
	}
	if shellTool(tool) {
		command = strings.ToLower(command)
		for _, idle := range []string{"autopilot inbox", "autopilot status", "autopilot runs", "autopilot ping", "autopilot fault", "autopilot tell", "autopilot post", "agtermctl", "opencode session", "opencode db", "sleep ", "wait ", "run/", "git status", "git diff", "git log", "git show"} {
			if strings.Contains(command, idle) {
				return false
			}
		}
		words := strings.Fields(command)
		if len(words) == 0 {
			return false
		}
		switch filepath.Base(words[0]) {
		case "cat", "ls", "pwd", "ps", "date", "stat", "head", "tail", "sed", "awk", "rg", "grep", "find", "wc", "echo", "printf":
			return false
		}
	}
	return tool != ""
}

type activityRecord struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Message struct {
		Content []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			ToolUseID string `json:"tool_use_id"`
			Input struct {
				Command    string `json:"command"`
				FilePath   string `json:"filePath"`
				ClaudePath string `json:"file_path"`
			} `json:"input"`
		} `json:"content"`
	} `json:"message"`
}

func (a Activity) claudeProgress(ctx context.Context, agent string) (Progress, error) {
	var progress Progress
	for _, pattern := range []string{fmt.Sprintf("%s.jsonl", agent), filepath.Join(agent, "subagents", "*.jsonl")} {
		paths, err := filepath.Glob(filepath.Join(a.ClaudeProjects, "*", pattern))
		if err != nil {
			return Progress{}, fmt.Errorf("cannot find Claude worker activity: %w", err)
		}
		for _, path := range paths {
			f, err := os.Open(path)
			if err != nil {
				return Progress{}, fmt.Errorf("cannot open Claude worker activity: %w", err)
			}
			p, err := claudeFileProgress(ctx, f)
			closeErr := f.Close()
			if err != nil {
				return Progress{}, err
			}
			if closeErr != nil {
				return Progress{}, fmt.Errorf("cannot close Claude worker activity: %w", closeErr)
			}
			if p.At.After(progress.At) {
				progress.At = p.At
			}
			progress.Busy = progress.Busy || p.Busy
		}
	}
	return progress, nil
}

func claudeFileProgress(ctx context.Context, f *os.File) (Progress, error) {
	info, err := f.Stat()
	if err != nil {
		return Progress{}, fmt.Errorf("cannot stat Claude worker activity: %w", err)
	}
	if _, err := f.Seek(max(0, info.Size()-tailBytes), io.SeekStart); err != nil {
		return Progress{}, fmt.Errorf("cannot seek Claude worker activity: %w", err)
	}
	reader := bufio.NewReader(f)
	active := map[string]bool{}
	var progress Progress
	for {
		if ctx.Err() != nil {
			return Progress{}, fmt.Errorf("Claude activity check ended: %w", ctx.Err())
		}
		line, err := reader.ReadBytes('\n')
		var record activityRecord
		if json.Unmarshal(line, &record) == nil {
			for _, content := range record.Message.Content {
				switch content.Type {
				case "tool_use":
					path := content.Input.FilePath
					if path == "" {
						path = content.Input.ClaudePath
					}
					if !workTool(content.Name, content.Input.Command, path) {
						continue
					}
					if record.Timestamp.After(progress.At) {
						progress.At = record.Timestamp
					}
					if shellTool(content.Name) {
						active[content.ID] = true
					}
				case "tool_result":
					if active[content.ToolUseID] && record.Timestamp.After(progress.At) {
						progress.At = record.Timestamp
					}
					delete(active, content.ToolUseID)
				}
			}
		}
		if errors.Is(err, io.EOF) {
			progress.Busy = len(active) > 0
			return progress, nil
		}
		if err != nil {
			return Progress{}, fmt.Errorf("cannot read Claude worker activity: %w", err)
		}
	}
}
