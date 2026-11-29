package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	maxViewText = 600
	maxViewArg  = 140
)

// ItemView shows the live work on one item: what the subagents of the run session say and call while the item is
// active, read from their Claude Code transcripts. It costs no tokens.
type ItemView struct {
	Base string
	ID   string
	// Projects is the folder of the Claude Code transcripts.
	Projects string
	Out      io.Writer
	Poll     time.Duration

	offsets map[string]int64
	shown   ItemState
}

// Run follows the item until the context ends.
func (v *ItemView) Run(ctx context.Context) error {
	for {
		if err := v.Step(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(v.Poll):
		}
	}
}

type viewLine struct {
	at   time.Time
	text string
}

// Step shows what is new since the last step.
func (v *ItemView) Step() error {
	before, err := v.item()
	if err != nil {
		return err
	}
	var lines []viewLine
	if len(before.Spans) > 0 && before.ClaudeSession != "" {
		if lines, err = v.read(before.ClaudeSession); err != nil {
			return err
		}
	}
	// the item is read again after the lines, so a start or an end that is older than a line is known
	item, err := v.item()
	if err != nil {
		return err
	}
	if v.shown != item.State && item.State != ItemDone && item.State != ItemBlocked {
		v.header(item)
	}
	slices.SortStableFunc(lines, func(a, b viewLine) int { return a.at.Compare(b.at) })
	for _, l := range lines {
		if item.Covers(l.at) {
			fmt.Fprintln(v.Out, l.text)
		}
	}
	if v.shown != item.State {
		v.header(item)
	}
	return nil
}

func (v *ItemView) header(item Item) {
	v.shown = item.State
	names := map[ItemState]string{ItemWaiting: "waiting", ItemActive: "working", ItemDone: "done", ItemBlocked: "blocked"}
	fmt.Fprintf(v.Out, "── %s: %s ──\n", item.Label, names[item.State])
}

func (v *ItemView) item() (Item, error) {
	items, err := LoadItems(v.Base)
	if err != nil {
		return Item{}, err
	}
	i := slices.IndexFunc(items, func(item Item) bool { return item.ID == v.ID })
	if i < 0 {
		return Item{}, fmt.Errorf("item %s is not open", v.ID)
	}
	return items[i], nil
}

// read returns the new lines of every subagent transcript of the session.
func (v *ItemView) read(session string) ([]viewLine, error) {
	if v.offsets == nil {
		v.offsets = map[string]int64{}
	}
	dirs, err := filepath.Glob(filepath.Join(v.Projects, "*", session, "subagents"))
	if err != nil {
		return nil, fmt.Errorf("cannot find the transcripts of %s: %w", session, err)
	}
	var lines []viewLine
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || d.IsDir() || filepath.Ext(path) != ".jsonl" {
				return err
			}
			got, err := v.readFile(path)
			lines = append(lines, got...)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("cannot read the transcripts in %s: %w", dir, err)
		}
	}
	return lines, nil
}

func (v *ItemView) readFile(path string) ([]viewLine, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(v.offsets[path], io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	// the last line may still be written
	end := bytes.LastIndexByte(data, '\n') + 1
	v.offsets[path] += int64(end)
	var lines []viewLine
	for _, raw := range bytes.Split(data[:end], []byte("\n")) {
		lines = append(lines, transcriptLines(raw)...)
	}
	return lines, nil
}

// transcriptLines turns one transcript record into the lines a person reads; a record of another kind gives none.
func transcriptLines(raw []byte) []viewLine {
	var record struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Message   struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(raw, &record) != nil || record.Type != "assistant" {
		return nil
	}
	var blocks []struct {
		Type  string         `json:"type"`
		Text  string         `json:"text"`
		Name  string         `json:"name"`
		Input map[string]any `json:"input"`
	}
	if json.Unmarshal(record.Message.Content, &blocks) != nil {
		return nil
	}
	var lines []viewLine
	for _, b := range blocks {
		switch {
		case b.Type == "text" && strings.TrimSpace(b.Text) != "":
			lines = append(lines, viewLine{at: record.Timestamp, text: printable(b.Text, maxViewText)})
		case b.Type == "tool_use":
			lines = append(lines, viewLine{at: record.Timestamp, text: strings.TrimSpace(fmt.Sprintf("• %s %s", b.Name, printable(toolArg(b.Input), maxViewArg)))})
		}
	}
	return lines
}

func toolArg(input map[string]any) string {
	for _, key := range []string{"description", "file_path", "command", "pattern", "skill"} {
		if s, ok := input[key].(string); ok && s != "" {
			return strings.ReplaceAll(s, "\n", " ")
		}
	}
	return ""
}

// printable drops control characters, so a transcript cannot drive the terminal, and cuts the text.
func printable(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r != '\n' && !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > limit {
		return fmt.Sprintf("%s…", string(r[:limit-1]))
	}
	return s
}
