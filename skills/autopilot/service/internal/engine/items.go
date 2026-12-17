package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/sadensmol/autopilot/internal/agterm"
	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	itemsFile    = "items.json"
	itemsLock    = "items.lock"
	maxItemLabel = 40
)

var itemIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// ItemState is how far the work on an item is. The names of all but ItemWaiting are agterm status names.
type ItemState string

const (
	ItemWaiting ItemState = "idle"
	ItemActive  ItemState = "active"
	ItemDone    ItemState = "completed"
	ItemBlocked ItemState = "blocked"
)

// ItemSpan is one stretch of work on an item; End is zero while the work goes on.
type ItemSpan struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end,omitzero"`
}

// Item is one problem, fix or step of a run. Its row under the run session only shows the work: the work itself is
// done by the subagents of the run session.
type Item struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	State ItemState `json:"state"`
	// RowID is the agterm session of the row.
	RowID string `json:"row_id,omitempty"`
	// ClaudeSession is the Claude Code session whose subagents do the work; it is empty in another harness, also in
	// Antigravity, whose subagents the item view does not read.
	ClaudeSession string     `json:"claude_session,omitempty"`
	Spans         []ItemSpan `json:"spans,omitempty"`
}

// Covers reports whether the item was worked on at the time.
func (i Item) Covers(at time.Time) bool {
	return slices.ContainsFunc(i.Spans, func(s ItemSpan) bool {
		return !at.Before(s.Start) && (s.End.IsZero() || !at.After(s.End))
	})
}

// LoadItems reads the items of a run; a run without rows has none.
func LoadItems(base string) ([]Item, error) {
	raw, err := os.ReadFile(filepath.Join(RunFolder(base), itemsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the items: %w", err)
	}
	var items []Item
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("cannot parse the items: %w", err)
	}
	return items, nil
}

// changeItems applies change to the items of a run; a lock orders the run session and its subagents.
func changeItems(base string, change func([]Item) ([]Item, error)) error {
	dir := RunFolder(base)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("cannot make the run folder: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, itemsLock), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("cannot open the items lock: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("cannot lock the items: %w", err)
	}
	items, err := LoadItems(base)
	if err != nil {
		return err
	}
	items, err = change(items)
	if err != nil {
		return err
	}
	return writeItems(base, items)
}

func writeItems(base string, items []Item) error {
	raw, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot encode the items: %w", err)
	}
	path := filepath.Join(RunFolder(base), itemsFile)
	tmp := fmt.Sprintf("%s.tmp", path)
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("cannot write the items: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("cannot replace the items: %w", err)
	}
	return nil
}

// IRows is the part of the agterm client that the rows use.
type IRows interface {
	NewSession(ctx context.Context, d agterm.NewSessionData) (string, error)
	State(ctx context.Context, sessionID string) (agterm.SessionState, error)
	SetStatus(ctx context.Context, sessionID, state string, blink bool) error
	Close(ctx context.Context, sessionID string) error
}

type RowsData struct {
	Rows IRows
	// RunSession is the parent of every row; ClaudeSession is its Claude Code session, when it has one.
	RunSession    string
	ClaudeSession string
	// Program is the autopilot binary that a row runs.
	Program string
	Now     func() time.Time
}

// Rows shows the items of a run as rows under its session. A row is a view: what agterm refuses is returned as a
// warning, and the state of the item is kept.
type Rows struct {
	d RowsData
}

func NewRows(d RowsData) *Rows {
	return &Rows{d: d}
}

// OpenItem is an item that gets a row.
type OpenItem struct {
	ID    string
	Label string
}

// Open gives every item a row, waiting. An item that has a live row keeps it and its history.
func (r *Rows) Open(ctx context.Context, base string, open []OpenItem) (warnings []string, err error) {
	for _, o := range open {
		if !itemIDPattern.MatchString(o.ID) {
			return nil, fmt.Errorf("item id %q must match [a-z][a-z0-9-]*", o.ID)
		}
		if strings.TrimSpace(o.Label) == "" {
			return nil, fmt.Errorf("item %s has no label", o.ID)
		}
	}
	err = changeItems(base, func(items []Item) ([]Item, error) {
		for _, o := range open {
			i := slices.IndexFunc(items, func(item Item) bool { return item.ID == o.ID })
			if i < 0 {
				items = append(items, Item{ID: o.ID, State: ItemWaiting})
				i = len(items) - 1
			}
			item := &items[i]
			item.Label, item.ClaudeSession = shortLabel(o.Label), r.d.ClaudeSession
		}
		// the viewer of a new row ends when the file does not hold its item yet
		if err := writeItems(base, items); err != nil {
			return nil, err
		}
		for _, o := range open {
			i := slices.IndexFunc(items, func(item Item) bool { return item.ID == o.ID })
			warnings = append(warnings, r.show(ctx, base, &items[i])...)
		}
		return items, nil
	})
	return warnings, err
}

// Set moves an item to a state and shows it on its row; a row that is gone comes back.
func (r *Rows) Set(ctx context.Context, base, id string, state ItemState) (warnings []string, err error) {
	err = changeItems(base, func(items []Item) ([]Item, error) {
		i := slices.IndexFunc(items, func(item Item) bool { return item.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("item %s is not open: %w", id, domain.ErrNotFound)
		}
		item := &items[i]
		now := r.d.Now().UTC()
		working := len(item.Spans) > 0 && item.Spans[len(item.Spans)-1].End.IsZero()
		switch {
		case state == ItemActive && !working:
			item.Spans = append(item.Spans, ItemSpan{Start: now})
		case state != ItemActive && working:
			item.Spans[len(item.Spans)-1].End = now
		}
		item.State = state
		warnings = r.show(ctx, base, item)
		return items, nil
	})
	return warnings, err
}

// show makes sure that the item has a live row with its status.
func (r *Rows) show(ctx context.Context, base string, item *Item) []string {
	if item.RowID != "" {
		_, err := r.d.Rows.State(ctx, item.RowID)
		if err != nil && !errors.Is(err, agterm.ErrNoSession) {
			return []string{fmt.Sprintf("cannot read the row of %s: %v", item.ID, err)}
		}
		if err != nil {
			item.RowID = ""
		}
	}
	if item.RowID == "" {
		id, err := r.d.Rows.NewSession(ctx, agterm.NewSessionData{
			Parent: r.d.RunSession, Cwd: base, Name: item.Label,
			Command: fmt.Sprintf("%s item view %s %s", shellQuote(r.d.Program), shellQuote(base), item.ID),
		})
		if err != nil {
			return []string{fmt.Sprintf("cannot open the row of %s: %v", item.ID, err)}
		}
		item.RowID = id
	}
	if err := r.d.Rows.SetStatus(ctx, item.RowID, string(item.State), false); err != nil {
		return []string{fmt.Sprintf("cannot show the status of %s: %v", item.ID, err)}
	}
	return nil
}

// Close closes the rows of every item that is not worked on and forgets those items.
func (r *Rows) Close(ctx context.Context, base string) (warnings []string, err error) {
	err = changeItems(base, func(items []Item) ([]Item, error) {
		var kept []Item
		for _, item := range items {
			if item.State == ItemActive {
				kept = append(kept, item)
				continue
			}
			if item.RowID == "" {
				continue
			}
			if err := r.d.Rows.Close(ctx, item.RowID); err != nil {
				warnings = append(warnings, fmt.Sprintf("cannot close the row of %s: %v", item.ID, err))
				kept = append(kept, item)
			}
		}
		return kept, nil
	})
	return warnings, err
}

func shortLabel(label string) string {
	r := []rune(strings.TrimSpace(label))
	if len(r) > maxItemLabel {
		return fmt.Sprintf("%s…", string(r[:maxItemLabel-1]))
	}
	return string(r)
}

func shellQuote(s string) string {
	return fmt.Sprintf("'%s'", strings.ReplaceAll(s, "'", `'\''`))
}
