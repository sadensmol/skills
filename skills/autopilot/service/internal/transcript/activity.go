package transcript

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Progress struct {
	At   time.Time
	Busy bool
}

type Activity struct {
	ClaudeProjects string
	OpenCodeDB     string
}

func (a Activity) Progress(ctx context.Context, dir, agent string) (Progress, error) {
	if agent != "" {
		return a.claudeProgress(ctx, agent)
	}
	path := a.OpenCodeDB
	if path == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return Progress{}, fmt.Errorf("cannot find the OpenCode data folder: %w", err)
			}
			data = filepath.Join(home, ".local", "share")
		}
		path = filepath.Join(data, "opencode", "opencode.db")
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return Progress{}, nil
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(1000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return Progress{}, fmt.Errorf("cannot open OpenCode activity: %w", err)
	}
	defer db.Close()
	// only tool metadata crosses the adapter; message text and tool outputs stay in the native store.
	rows, err := db.QueryContext(ctx, `with recursive run_dirs(directory) as (values (?), (?)),
	coordinator(id, created) as (
		select id, time_created from session
		where directory in (select directory from run_dirs) and parent_id is null and time_archived is null
		order by time_created desc, id desc limit 1
	), continued(id) as (
		select child.id from coordinator c
		cross join part resumed on resumed.session_id = c.id
		cross join session child on child.id = json_extract(resumed.data, '$.state.metadata.sessionId')
		cross join session original on original.id = child.parent_id
		where json_extract(resumed.data, '$.type') = 'tool' and json_extract(resumed.data, '$.tool') = 'task'
			and json_extract(resumed.data, '$.state.status') in ('completed', 'running')
			and json_extract(resumed.data, '$.state.input.task_id') = child.id
			and json_extract(resumed.data, '$.state.metadata.parentSessionId') = c.id
			and json_extract(resumed.data, '$.state.input.subagent_type') in ('autopilot-builder', 'autopilot-qa', 'autopilot-reviewer')
			and json_extract(resumed.data, '$.state.time.start') >= c.created
			and json_extract(resumed.data, '$.state.time.start') > 0
			and (json_extract(resumed.data, '$.state.status') = 'running'
				or json_extract(resumed.data, '$.state.time.end') >= json_extract(resumed.data, '$.state.time.start'))
			and child.directory in (select directory from run_dirs)
			and original.directory in (select directory from run_dirs)
			and original.parent_id is null and original.time_created < c.created
			and exists (
				select 1 from part launched where launched.session_id = original.id
					and json_extract(launched.data, '$.type') = 'tool' and json_extract(launched.data, '$.tool') = 'task'
					and json_extract(launched.data, '$.state.metadata.sessionId') = child.id
					and coalesce(json_extract(launched.data, '$.state.input.task_id'), '') = ''
				group by launched.session_id having count(*) = 1
					and min(json_extract(launched.data, '$.state.metadata.parentSessionId')) = original.id
					and min(json_extract(launched.data, '$.state.input.subagent_type')) = json_extract(resumed.data, '$.state.input.subagent_type')
					and min(json_extract(launched.data, '$.state.status')) = 'completed'
					and min(json_extract(launched.data, '$.state.time.start')) > 0
					and min(json_extract(launched.data, '$.state.time.start')) >= original.time_created
					and min(json_extract(launched.data, '$.state.time.end')) >= min(json_extract(launched.data, '$.state.time.start'))
					and max(json_extract(launched.data, '$.state.time.end')) <= json_extract(resumed.data, '$.state.time.start')
			)
	), workers(id) as (
		select id from coordinator
		union select id from continued
		union select s.id from workers w cross join session s on s.parent_id = w.id
			where s.directory in (select directory from run_dirs)
	)
	select p.time_updated, json_extract(p.data, '$.tool'),
		coalesce(json_extract(p.data, '$.state.input.command'), ''),
		coalesce(json_extract(p.data, '$.state.input.filePath'), json_extract(p.data, '$.state.input.file_path'), ''),
		coalesce(json_extract(p.data, '$.state.status'), '')
	from workers w cross join part p on p.session_id = w.id
	where json_extract(p.data, '$.type') = 'tool'`, dir, realPath(dir))
	if err != nil {
		return Progress{}, fmt.Errorf("cannot query OpenCode worker activity: %w", err)
	}
	defer rows.Close()
	var progress Progress
	for rows.Next() {
		var updated int64
		var tool, command, path, status string
		if err := rows.Scan(&updated, &tool, &command, &path, &status); err != nil {
			return Progress{}, fmt.Errorf("cannot read OpenCode tool activity: %w", err)
		}
		if !workTool(tool, command, path) {
			continue
		}
		at := time.UnixMilli(updated)
		if at.After(progress.At) {
			progress.At = at
		}
		if status == "running" && shellTool(tool) {
			progress.Busy = true
		}
	}
	if err := rows.Err(); err != nil {
		return Progress{}, fmt.Errorf("cannot read OpenCode activity rows: %w", err)
	}
	return progress, nil
}

func shellTool(tool string) bool {
	return tool == "bash" || tool == "Bash" || tool == "shell" || tool == "background_shell"
}

func workTool(tool, command, path string) bool {
	switch strings.ToLower(tool) {
	case "edit", "write", "multiedit":
		if path == "" || strings.HasPrefix(filepath.ToSlash(path), "run/") || strings.Contains(filepath.ToSlash(path), "/run/") || filepath.Ext(path) == ".log" {
			return false
		}
	case "bash", "shell", "background_shell":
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
