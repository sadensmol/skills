package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

// agy keeps each conversation, a subagent's too, in <brain>/<conversation id>/.system_generated
const (
	agyGenerated    = ".system_generated"
	agyTranscript   = "logs/transcript_full.jsonl"
	agySubagents    = "subagents"
	agyMessages     = "messages"
	agyPlanner      = "PLANNER_RESPONSE"
	agyToolResult   = "GENERIC"
	agySystem       = "SYSTEM_MESSAGE"
	agyRunning      = "RUNNING"
	agyDone         = "DONE"
	agyShell        = "run_command"
	agyInvoke       = "invoke_subagent"
	agySend         = "send_message"
	agyWorkerLimit  = 64
	agyCompletedTag = "Completed At: "
)

var (
	agyID     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	agyTaskID = regexp.MustCompile(`task id: (\S+)`)
)

// AntigravityBrain is the folder of the agy conversations of the user whose home is home.
func AntigravityBrain(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli", "brain")
}

// agyStep is one line of an agy transcript.
type agyStep struct {
	raw       json.RawMessage
	Index     int       `json:"step_index"`
	Source    string    `json:"source"`
	Type      string    `json:"type"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	Content   string    `json:"content"`
	ToolCalls []agyCall `json:"tool_calls"`
	Input     int       `json:"input_tokens"`
	CacheRead int       `json:"cache_read_tokens"`
}

type agyCall struct {
	Name string                     `json:"name"`
	Args map[string]json.RawMessage `json:"args"`
}

func (c agyCall) arg(keys ...string) string {
	for _, key := range keys {
		var value string
		if json.Unmarshal(c.Args[key], &value) == nil && value != "" {
			return value
		}
	}
	return ""
}

// path is the file that a native file tool of agy writes or edits; empty for another tool.
func (c agyCall) path() string {
	return c.arg("Path", "TargetFile", "AbsolutePath")
}

// kind is the activity tool name of the call: bash, write, edit, or the agy name of another tool.
func (c agyCall) kind() string {
	switch c.Name {
	case agyShell:
		return "bash"
	case "write_file", "write_to_file":
		return "write"
	case "edit_file", "replace_file_content", "multi_replace_file_content":
		return "edit"
	}
	return c.Name
}

// agyInvocation is a tool call and the step that holds its result, nil while it runs; agy appends the results of a
// step's calls in the order of the calls.
type agyInvocation struct {
	step   agyStep
	index  int
	call   agyCall
	result *agyStep
}

// completed is when the tool ended, from the result's own stamp; zero while it runs.
func (i agyInvocation) completed() time.Time {
	if i.result == nil {
		return time.Time{}
	}
	for _, line := range strings.Split(i.result.Content, "\n") {
		if stamp, ok := strings.CutPrefix(line, agyCompletedTag); ok {
			if at, err := time.Parse(time.RFC3339, strings.TrimSpace(stamp)); err == nil {
				return at
			}
		}
	}
	return i.result.CreatedAt
}

func agyInvocations(steps []agyStep) []agyInvocation {
	var invocations []agyInvocation
	var pending []int
	for _, step := range steps {
		switch step.Type {
		case agyPlanner:
			for i, call := range step.ToolCalls {
				invocations = append(invocations, agyInvocation{step: step, index: i, call: call})
				pending = append(pending, len(invocations)-1)
			}
		case agyToolResult:
			if len(pending) == 0 {
				continue
			}
			result := step
			invocations[pending[0]].result = &result
			pending = pending[1:]
		}
	}
	return invocations
}

func parseAgySteps(body []byte) ([]agyStep, error) {
	var steps []agyStep
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), auditLimit)
	for scanner.Scan() {
		line := bytes.TrimSpace(bytes.TrimLeft(scanner.Bytes(), "\x00"))
		if len(line) == 0 {
			continue
		}
		var step agyStep
		if err := json.Unmarshal(line, &step); err != nil {
			return nil, fmt.Errorf("cannot decode agy transcript step: %w", err)
		}
		step.raw = append(json.RawMessage(nil), line...)
		steps = append(steps, step)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("cannot scan agy transcript: %w", err)
	}
	return steps, nil
}

func agyTranscriptPath(brain, conversation string) string {
	return filepath.Join(brain, conversation, agyGenerated, agyTranscript)
}

// readAgySteps reads the transcript of a conversation; none for a conversation with no transcript yet. A step that is
// still written at the end is left out.
func readAgySteps(brain, conversation string) ([]agyStep, error) {
	data, err := os.ReadFile(agyTranscriptPath(brain, conversation))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the agy transcript of %s: %w", conversation, err)
	}
	if end := bytes.LastIndexByte(data, '\n'); end >= 0 && !json.Valid(bytes.TrimSpace(data[end:])) {
		data = data[:end]
	}
	steps, err := parseAgySteps(data)
	if err != nil {
		return nil, fmt.Errorf("cannot read the agy transcript of %s: %w", conversation, err)
	}
	return steps, nil
}

type agySubagent struct {
	ConversationID string `json:"conversationId"`
	Descriptor     struct {
		TypeName string `json:"typeName"`
	} `json:"subagentDescriptor"`
	SpawnStep int `json:"spawnStepIndex"`
}

// agyChildren are the subagents that the conversation invoked.
func agyChildren(brain, conversation string) ([]agySubagent, error) {
	dir := filepath.Join(brain, conversation, agyGenerated, agySubagents)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot list the subagents of %s: %w", conversation, err)
	}
	var children []agySubagent
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("cannot read subagent %s: %w", entry.Name(), err)
		}
		var child agySubagent
		if err := json.Unmarshal(data, &child); err != nil {
			return nil, fmt.Errorf("cannot read subagent %s: %w", entry.Name(), err)
		}
		if !agyID.MatchString(child.ConversationID) || fmt.Sprintf("%s.json", child.ConversationID) != entry.Name() {
			return nil, fmt.Errorf("subagent %s has an invalid conversation id", entry.Name())
		}
		children = append(children, child)
	}
	return children, nil
}

// AntigravityConversation is the agy conversation of the run: the stored one, else the one that the hook of its
// session wrote to the session file; empty when neither is there yet.
func AntigravityConversation(run domain.Run) (string, error) {
	if run.AgentSession != "" {
		return run.AgentSession, nil
	}
	if run.WorktreeBase == "" {
		return "", nil
	}
	return ReadAntigravitySessionFile(domain.AntigravitySessionPath(run.WorktreeBase))
}

// ReadAntigravitySessionFile reads the conversation id that agy's hook wrote; empty while the file is missing.
func ReadAntigravitySessionFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot read the agy session file %s: %w", path, err)
	}
	id := strings.TrimSpace(string(data))
	if id != "" && !agyID.MatchString(id) {
		return "", fmt.Errorf("the agy session file %s holds no conversation id", path)
	}
	return id, nil
}

// HasAntigravityConversation reports whether agy stored the transcript of the conversation.
func HasAntigravityConversation(brain, conversation string) (bool, error) {
	if !agyID.MatchString(conversation) {
		return false, nil
	}
	_, err := os.Stat(agyTranscriptPath(brain, conversation))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot look for the agy transcript of %s: %w", conversation, err)
	}
	return true, nil
}

// AntigravityTokens is the context size of an agy conversation: the input of its newest model call. It is 0 for a
// conversation with no transcript or no model call yet.
func AntigravityTokens(brain, conversation string) (int, error) {
	if conversation == "" {
		return 0, nil
	}
	f, err := os.Open(agyTranscriptPath(brain, conversation))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("cannot open the agy transcript of %s: %w", conversation, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("cannot read the size of the agy transcript of %s: %w", conversation, err)
	}
	if _, err := f.Seek(max(0, info.Size()-tailBytes), io.SeekStart); err != nil {
		return 0, fmt.Errorf("cannot read the end of the agy transcript of %s: %w", conversation, err)
	}
	tokens := 0
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadBytes('\n')
		var step agyStep
		// the first line of the tail, and one that is still being written, can be cut
		if json.Unmarshal(line, &step) == nil && step.Type == agyPlanner && step.Input+step.CacheRead > 0 {
			tokens = step.Input + step.CacheRead
		}
		if errors.Is(err, io.EOF) {
			return tokens, nil
		}
		if err != nil {
			return 0, fmt.Errorf("cannot read the agy transcript of %s: %w", conversation, err)
		}
	}
}

// RunProgress is the newest work of the run in its own harness.
func (a Activity) RunProgress(ctx context.Context, run domain.Run) (Progress, error) {
	if run.NativeHarness() != domain.HarnessAntigravity {
		return a.Progress(ctx, run.WorktreeBase, run.AgentSession)
	}
	conversation, err := AntigravityConversation(run)
	if err != nil {
		return Progress{}, err
	}
	return a.antigravityProgress(ctx, conversation)
}

// antigravityProgress reads the work of the coordinator conversation and of every subagent below it.
func (a Activity) antigravityProgress(ctx context.Context, coordinator string) (Progress, error) {
	var progress Progress
	if coordinator == "" {
		return progress, nil
	}
	workers := []string{coordinator}
	for i := 0; i < len(workers); i++ {
		if ctx.Err() != nil {
			return Progress{}, fmt.Errorf("agy activity check ended: %w", ctx.Err())
		}
		steps, err := readAgySteps(a.AntigravityBrain, workers[i])
		if err != nil {
			return Progress{}, err
		}
		p := agyStepsProgress(workers[i], steps)
		if p.At.After(progress.At) {
			progress.At = p.At
		}
		progress.Busy = progress.Busy || p.Busy
		children, err := agyChildren(a.AntigravityBrain, workers[i])
		if err != nil {
			return Progress{}, err
		}
		for _, child := range children {
			if len(workers) < agyWorkerLimit && !slices.Contains(workers, child.ConversationID) {
				workers = append(workers, child.ConversationID)
			}
		}
	}
	return progress, nil
}

func agyStepsProgress(conversation string, steps []agyStep) Progress {
	var progress Progress
	for _, inv := range agyInvocations(steps) {
		kind, command, path := inv.call.kind(), inv.call.arg("CommandLine"), inv.call.path()
		if !workTool(kind, command, path) {
			continue
		}
		if inv.step.CreatedAt.After(progress.At) {
			progress.At = inv.step.CreatedAt
		}
		if !shellTool(kind) {
			continue
		}
		if done := inv.completed(); done.After(progress.At) {
			progress.At = done
		}
		if inv.result == nil || inv.result.Status == agyRunning && !agyTaskEnded(steps, inv.result) {
			progress.Busy = true
		}
	}
	return progress
}

// agyTaskEnded reports whether a background command has ended: agy then sends its conversation a message from the
// task.
func agyTaskEnded(steps []agyStep, result *agyStep) bool {
	m := agyTaskID.FindStringSubmatch(result.Content)
	if m == nil {
		return false
	}
	sender := fmt.Sprintf("sender=%s ", m[1])
	for _, step := range steps {
		if step.Type == agySystem && step.Index > result.Index && strings.Contains(step.Content, sender) {
			return true
		}
	}
	return false
}
