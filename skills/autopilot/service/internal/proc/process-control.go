package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/rs/zerolog/log"
	"github.com/sadensmol/autopilot/internal/domain"
)

type ProcessInfo struct {
	Status       domain.ProcessStatus
	ParentPID    int
	EffectiveUID int
	WorkingDir   string
	Name         string
	Executable   string
	Args         []string
}

type IProcessInspector interface {
	List(ctx context.Context) ([]ProcessInfo, error)
	Inspect(ctx context.Context, pid int) (ProcessInfo, error)
}

type IProcessHandle interface {
	Signal(sig syscall.Signal) error
	Close() error
}

type ProcessControlData struct {
	Inspector    IProcessInspector
	OpenHandle   func(pid int) (IProcessHandle, error)
	ServicePID   int
	EffectiveUID int
}

type ProcessControl struct {
	d ProcessControlData
}

func NewProcessControl(d ProcessControlData) *ProcessControl {
	return &ProcessControl{d: d}
}

func (c *ProcessControl) FreezeCandidates(ctx context.Context, dir string, otherRunDirs []string) ([]domain.ProcessStatus, error) {
	result := []domain.ProcessStatus{}
	if !filepath.IsAbs(dir) || c.d.Inspector == nil {
		return result, nil
	}
	dir = canonicalDir(dir)
	others := canonicalRunDirs(otherRunDirs)
	all, err := c.d.Inspector.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot list execution candidates: %w", err)
	}
	byPID := make(map[int]ProcessInfo, len(all))
	for _, process := range all {
		byPID[process.Status.Identity.PID] = process
	}
	protected := c.protectedExecution(byPID)
	for _, p := range all {
		id := p.Status.Identity
		if !id.Valid() || protected[id.PID] || protectedProgram(p) ||
			p.Status.State == 'Z' || p.Status.State == 'X' {
			continue
		}
		if c.ownedExecution(p, byPID, dir, others) {
			result = append(result, p.Status)
		}
	}
	slices.SortFunc(result, func(a, b domain.ProcessStatus) int { return a.Identity.PID - b.Identity.PID })
	return result, nil
}

func (c *ProcessControl) protectedExecution(byPID map[int]ProcessInfo) map[int]bool {
	protected := map[int]bool{}
	for pid, p := range byPID {
		if pid == c.d.ServicePID || sessionAnchor(p) || autopilotWaiter(p) {
			for pid > 1 && !protected[pid] {
				protected[pid] = true
				pid = byPID[pid].ParentPID
			}
		}
	}
	return protected
}

func canonicalRunDirs(dirs []string) []string {
	result := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if filepath.IsAbs(dir) {
			result = append(result, canonicalDir(dir))
		}
	}
	return result
}

func canonicalDir(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return filepath.Clean(dir)
}

func insideDir(path, dir string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, fmt.Sprintf("..%c", filepath.Separator))
}

func (c *ProcessControl) ownedExecution(p ProcessInfo, byPID map[int]ProcessInfo, dir string, others []string) bool {
	parentDir := filepath.Dir(dir)
	otherRun := func(cwd string) bool {
		return slices.ContainsFunc(others, func(other string) bool { return insideDir(cwd, other) }) ||
			filepath.Base(parentDir) == domain.RunsFolder && cwd != parentDir &&
				insideDir(cwd, parentDir) && !insideDir(cwd, dir)
	}
	seen := map[int]bool{}
	inRun := false
	anchored := false
	agentInRun := false
	for {
		id := p.Status.Identity
		if !id.Valid() || seen[id.PID] || p.EffectiveUID != c.d.EffectiveUID ||
			!filepath.IsAbs(p.WorkingDir) || strings.HasSuffix(p.WorkingDir, " (deleted)") {
			return false
		}
		seen[id.PID] = true
		if id.PID == c.d.ServicePID {
			return inRun
		}
		if otherRun(p.WorkingDir) {
			return false
		}
		if isAgent(p) {
			anchored = true
		}
		if insideDir(p.WorkingDir, dir) {
			inRun = true
			agentInRun = agentInRun || anchored
		}
		if p.ParentPID <= 1 {
			return p.ParentPID == 1 && agentInRun
		}
		parent, ok := byPID[p.ParentPID]
		if !ok || parent.Status.Identity.BootID != id.BootID ||
			parent.Status.Identity.PIDNamespace != id.PIDNamespace || parent.Status.Identity.StartTicks > id.StartTicks {
			return false
		}
		// Host processes are not ownership roots. Their working directory need not be that of the session they host.
		if anchored && (sessionAnchor(parent) && !isAgent(parent) || namedProgram(parent, "systemd")) {
			return agentInRun && !otherRun(parent.WorkingDir)
		}
		p = parent
	}
}

func namedProgram(p ProcessInfo, names ...string) bool {
	if slices.Contains(names, p.Name) || slices.Contains(names, filepath.Base(p.Executable)) {
		return true
	}
	if len(p.Args) > 0 && slices.Contains(names, filepath.Base(p.Args[0])) {
		return true
	}
	if len(p.Args) < 2 {
		return false
	}
	switch filepath.Base(p.Executable) {
	case "sh", "bash", "dash", "zsh", "node", "bun", "python", "python3":
		return slices.Contains(names, filepath.Base(p.Args[1]))
	}
	return false
}

func isAgent(p ProcessInfo) bool {
	if namedProgram(p, "claude", "opencode", "agy", "antigravity") {
		return true
	}
	return namedProgram(p, "node", "bun") && len(p.Args) > 1 &&
		(strings.HasSuffix(p.Args[1], "/@anthropic-ai/claude-code/cli.js") ||
			strings.HasSuffix(p.Args[1], "/opencode-ai/bin/opencode"))
}

func sessionAnchor(p ProcessInfo) bool {
	return isAgent(p) || namedProgram(p, "opencode-pty", "zmx", "agterm", "agterm-server", "tmux", "screen")
}

func autopilotWaiter(p ProcessInfo) bool {
	return namedProgram(p, "autopilot") && len(p.Args) >= 3 &&
		(p.Args[1] == "inbox" && p.Args[2] == "wait" || p.Args[1] == "item" && p.Args[2] == "view")
}

func protectedProgram(p ProcessInfo) bool {
	return sessionAnchor(p) || autopilotWaiter(p) ||
		namedProgram(p, "autopilot") && len(p.Args) > 1 && p.Args[1] == "serve"
}

func (c *ProcessControl) InspectInstance(ctx context.Context, identity domain.ProcessIdentity) (domain.ProcessStatus, bool, error) {
	p, same, err := c.inspect(ctx, identity)
	return p.Status, same, err
}

func (c *ProcessControl) inspect(ctx context.Context, identity domain.ProcessIdentity) (ProcessInfo, bool, error) {
	if !identity.Valid() {
		return ProcessInfo{}, false, nil
	}
	if c.d.Inspector == nil {
		return ProcessInfo{}, false, errors.New("process identity inspection is unavailable")
	}
	p, err := c.d.Inspector.Inspect(ctx, identity.PID)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return ProcessInfo{}, false, nil
	}
	if err != nil {
		return ProcessInfo{}, false, fmt.Errorf("cannot inspect process %d: %w", identity.PID, err)
	}
	return p, p.Status.Identity == identity && p.Status.State != 'Z' && p.Status.State != 'X', nil
}

func (c *ProcessControl) SignalInstance(ctx context.Context, identity domain.ProcessIdentity, sig syscall.Signal) (bool, error) {
	return c.signalInstance(ctx, identity, sig, nil)
}

type stopScope struct {
	dir    string
	others []string
}

func (c *ProcessControl) StopOwnedInstance(ctx context.Context, identity domain.ProcessIdentity, dir string, otherRunDirs []string) (bool, error) {
	if !filepath.IsAbs(dir) {
		return false, nil
	}
	return c.signalInstance(ctx, identity, syscall.SIGSTOP, &stopScope{
		dir: canonicalDir(dir), others: canonicalRunDirs(otherRunDirs),
	})
}

func (c *ProcessControl) signalInstance(ctx context.Context, identity domain.ProcessIdentity, sig syscall.Signal, scope *stopScope) (bool, error) {
	if !identity.Valid() {
		return false, nil
	}
	if c.d.OpenHandle == nil {
		return false, errors.New("identity-bound process signaling is unavailable")
	}
	h, err := c.d.OpenHandle(identity.PID)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot open process handle for %d: %w", identity.PID, err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msgf("cannot close process handle for %d", identity.PID)
		}
	}()
	var byPID map[int]ProcessInfo
	if scope != nil && c.d.Inspector != nil {
		all, err := c.d.Inspector.List(ctx)
		if err != nil {
			return false, fmt.Errorf("cannot verify current execution scope for %d: %w", identity.PID, err)
		}
		byPID = make(map[int]ProcessInfo, len(all))
		for _, process := range all {
			byPID[process.Status.Identity.PID] = process
		}
	}
	p, same, err := c.inspect(ctx, identity)
	if err != nil || !same {
		return false, err
	}
	if p.EffectiveUID != c.d.EffectiveUID || protectedProgram(p) || identity.PID == c.d.ServicePID || p.Status.State == 't' {
		return false, fmt.Errorf("process %d is not safe to signal", identity.PID)
	}
	if sig == syscall.SIGSTOP && (p.Status.State == 'T' || p.Status.StopPending) {
		return false, nil
	}
	if scope != nil {
		byPID[identity.PID] = p
		if c.protectedExecution(byPID)[identity.PID] || !c.ownedExecution(p, byPID, scope.dir, scope.others) {
			return false, nil
		}
	}
	if err := h.Signal(sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		return false, fmt.Errorf("cannot send %s to process %d: %w", sig, identity.PID, err)
	}
	return true, nil
}
