package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sadensmol/autopilot/internal/domain"
)

const ProjectPolicyFile = ".autopilot/config.json"

type projectPriorityPolicy struct {
	root string
	repo string
	branch string
	state string
	legacy string
	last domain.ProjectPriority
	known bool
	adopted bool
	source string
	problem string
	pending bool
	automation projectAutomationPolicy
	invalidAutomation bool
}

type projectAutomationPolicy struct {
	AutoMerge *bool `json:"auto_merge,omitempty"`
	AutoTest *bool `json:"auto_test,omitempty"`
	AutoFix *bool `json:"auto_fix,omitempty"`
}

type priorityState struct {
	Priority string `json:"priority"`
	Adopted bool `json:"adopted,omitempty"`
	projectAutomationPolicy
}

func (r Registry) WithProjectPolicies(settings Settings) (Registry, error) {
	root, err := filepath.EvalSymlinks(settings.WorkspaceFolder)
	if err != nil {
		return Registry{}, fmt.Errorf("cannot resolve the project policy workspace: %w", err)
	}
	r.Projects = slices.Clone(r.Projects)
	for i := range r.Projects {
		p := &r.Projects[i]
		policy := &projectPriorityPolicy{
			root: root, legacy: p.File, last: p.Priority,
			state: filepath.Join(root, ".workspace", "autopilot", "project-priorities", filepath.Base(p.File)),
			source: fmt.Sprintf("legacy:%s", p.File),
		}
		obj, err := readObject(p.File)
		if err != nil {
			return Registry{}, fmt.Errorf("cannot load legacy project priority: %w", err)
		}
		if value, ok := obj.keys[ProjectPriorityKey]; ok && !isNull(value) {
			policy.known = true
		}
		if err := policy.restore(); err != nil {
			return Registry{}, err
		}
		if len(p.Repos) == 1 {
			policy.branch = p.Repos[0].DefaultBranch
			rel, err := filepath.Rel(settings.WorkspaceFolder, settings.RepoPath(p.Repos[0].Name))
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, fmt.Sprintf("..%c", filepath.Separator)) {
				return Registry{}, fmt.Errorf("project %s policy repository is outside the workspace", p.SlackChannel)
			}
			policy.repo = filepath.Join(root, rel)
		}
		p.policy = policy
		if err := policy.refresh(); err != nil && (!policy.known || policy.invalidAutomation) {
			return Registry{}, fmt.Errorf("cannot load project %s policy: %w", p.SlackChannel, err)
		}
		p.Priority = policy.last
		if policy.automation.AutoMerge != nil {
			p.AutoMerge = *policy.automation.AutoMerge
		}
		if policy.automation.AutoTest != nil {
			p.AutoTest = *policy.automation.AutoTest
		}
		if policy.automation.AutoFix != nil {
			p.AutoFix = *policy.automation.AutoFix
		}
	}
	return r, nil
}

func (p *projectPriorityPolicy) restore() error {
	if err := p.safePath(p.state); err != nil {
		return err
	}
	raw, err := os.ReadFile(p.state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot read retained project priority: %w", err)
	}
	var saved priorityState
	if json.Unmarshal(raw, &saved) != nil || saved.Priority == "" || !saved.Adopted {
		return errors.New("retained project priority is invalid")
	}
	level, err := domain.ParseProjectPriority(saved.Priority)
	if err != nil {
		return errors.New("retained project priority has an invalid level")
	}
	p.last, p.known, p.adopted = level, true, true
	p.automation = saved.projectAutomationPolicy
	p.source = fmt.Sprintf("retained:%s", p.state)
	return nil
}

func (p *projectPriorityPolicy) safePath(path string) error {
	rel, err := filepath.Rel(p.root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, fmt.Sprintf("..%c", filepath.Separator)) {
		return errors.New("project policy path leaves the workspace")
	}
	current := p.root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == ".autopilot-runs" || part == ".autopilot-tests" || part == ".worktrees" {
			return errors.New("project policy cannot come from a run or test checkout")
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("cannot inspect project policy path: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("project policy path contains a symbolic link")
		}
	}
	return nil
}

func (p *projectPriorityPolicy) canonical() error {
	if p.repo == "" {
		return errors.New("project policy repository is ambiguous: exactly one registered repository is required")
	}
	if err := p.safePath(filepath.Join(p.repo, ProjectPolicyFile)); err != nil {
		return err
	}
	if err := p.safePath(filepath.Join(p.repo, ".git")); err != nil {
		return err
	}
	gitDir, err := os.Lstat(filepath.Join(p.repo, ".git"))
	if err != nil || !gitDir.IsDir() {
		return errors.New("project policy requires a primary Git checkout, not a linked worktree")
	}
	top, err := exec.Command("git", "-C", p.repo, "rev-parse", "--show-toplevel").Output()
	if err != nil || filepath.Clean(strings.TrimSpace(string(top))) != p.repo {
		return errors.New("project policy source is not its registered primary repository")
	}
	branch, err := exec.Command("git", "-C", p.repo, "symbolic-ref", "--quiet", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(branch)) != fmt.Sprintf("refs/heads/%s", p.branch) {
		return errors.New("project policy source is not on its registered default branch")
	}
	return nil
}

func (p *projectPriorityPolicy) refresh() error {
	p.problem = ""
	p.invalidAutomation = false
	path := filepath.Join(p.repo, ProjectPolicyFile)
	if p.repo == "" {
		p.problem = "project policy repository is ambiguous: exactly one registered repository is required"
		return errors.New(p.problem)
	}
	if err := p.safePath(path); err != nil {
		p.problem = err.Error()
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && !p.adopted {
		p.source = fmt.Sprintf("legacy:%s (repository policy missing)", p.legacy)
		return nil
	}
	if err != nil {
		p.problem = "repository project policy is missing or unreadable; retained the last proven priority"
		return errors.New(p.problem)
	}
	if err := p.canonical(); err != nil {
		p.problem = err.Error()
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		p.problem = "repository project policy must be a regular file of at most 64 KiB"
		return errors.New(p.problem)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		p.problem = "repository project policy is unreadable; retained the last proven priority"
		return errors.New(p.problem)
	}
	if len(raw) > 64<<10 {
		p.problem = "repository project policy exceeds 64 KiB"
		return errors.New(p.problem)
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(raw, &values) != nil || values == nil {
		p.problem = "repository project policy must be a JSON object"
		return errors.New(p.problem)
	}
	fields, err := pairsOf(raw)
	if err != nil {
		p.problem = "cannot read repository project policy keys"
		return errors.New(p.problem)
	}
	count := 0
	for _, field := range fields {
		if field.key == ProjectPriorityKey { count++ }
	}
	if count != 1 {
		p.problem = "repository project policy needs exactly one priority key"
		return errors.New(p.problem)
	}
	var automation projectAutomationPolicy
	for _, setting := range []struct {
		key string
		out **bool
	}{
		{key: autoMergeKey, out: &automation.AutoMerge},
		{key: autoTestKey, out: &automation.AutoTest},
		{key: autoFixKey, out: &automation.AutoFix},
	} {
		count := 0
		for _, field := range fields {
			if field.key == setting.key { count++ }
		}
		if count > 1 || count == 1 && json.Unmarshal(values[setting.key], setting.out) != nil {
			p.problem = fmt.Sprintf("repository project policy key %s must occur once and be true, false or null", setting.key)
			p.invalidAutomation = true
			return errors.New(p.problem)
		}
	}
	var name string
	if json.Unmarshal(values[ProjectPriorityKey], &name) != nil || name == "" {
		p.problem = "repository project policy needs an explicit priority"
		return errors.New(p.problem)
	}
	level, err := domain.ParseProjectPriority(name)
	if err != nil {
		p.problem = "repository project policy has an invalid priority"
		return errors.New(p.problem)
	}
	if !p.adopted || p.last != level || !equalAutomation(p.automation, automation) {
		if err := p.retain(level, automation); err != nil {
			p.problem = err.Error()
			return err
		}
	}
	p.last, p.known, p.adopted = level, true, true
	p.automation = automation
	p.source = path
	legacy, err := readObject(p.legacy)
	if err != nil {
		p.problem = "cannot inspect legacy project priority for migration"
		return errors.New(p.problem)
	}
	if _, exists := legacy.keys[ProjectPriorityKey]; exists {
		if err := editProjectFile(p.legacy, func(top []pair) ([]pair, error) {
			return slices.DeleteFunc(top, func(field pair) bool { return field.key == ProjectPriorityKey }), nil
		}); err != nil {
			p.problem = "cannot remove migrated legacy project priority"
			return errors.New(p.problem)
		}
	}
	p.pending = exec.Command("git", "-c", "core.fsmonitor=false", "-C", p.repo, "ls-files", "--error-unmatch", "--", ProjectPolicyFile).Run() != nil
	if !p.pending {
		p.pending = exec.Command("git", "-c", "core.fsmonitor=false", "-C", p.repo, "diff", "--no-ext-diff", "--no-textconv", "--quiet", "HEAD", "--", ProjectPolicyFile).Run() != nil
	}
	return nil
}

func equalAutomation(a, b projectAutomationPolicy) bool {
	for _, setting := range [][2]*bool{{a.AutoMerge, b.AutoMerge}, {a.AutoTest, b.AutoTest}, {a.AutoFix, b.AutoFix}} {
		if (setting[0] == nil) != (setting[1] == nil) || setting[0] != nil && *setting[0] != *setting[1] {
			return false
		}
	}
	return true
}

func (p *projectPriorityPolicy) retain(level domain.ProjectPriority, automation projectAutomationPolicy) error {
	if err := p.safePath(p.state); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.state), 0o700); err != nil {
		return fmt.Errorf("cannot create retained priority directory: %w", err)
	}
	raw, err := json.Marshal(priorityState{Priority: level.String(), Adopted: true, projectAutomationPolicy: automation})
	if err != nil {
		return fmt.Errorf("cannot encode retained project priority: %w", err)
	}
	return writePriorityFile(p.state, append(raw, '\n'))
}

func (p *projectPriorityPolicy) write(level domain.ProjectPriority) error {
	if err := p.canonical(); err != nil {
		return err
	}
	path := filepath.Join(p.repo, ProjectPolicyFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("cannot create project policy directory: %w", err)
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		raw, err := json.MarshalIndent(map[string]string{ProjectPriorityKey: level.String()}, "", "  ")
		if err != nil {
			return fmt.Errorf("cannot encode project priority: %w", err)
		}
		if err := writePriorityFile(path, append(raw, '\n')); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("cannot inspect project policy: %w", err)
	} else {
		value, err := json.Marshal(level.String())
		if err != nil {
			return fmt.Errorf("cannot encode project priority: %w", err)
		}
		if err := editProjectFile(path, func(top []pair) ([]pair, error) {
			return setKey(top, ProjectPriorityKey, value), nil
		}); err != nil {
			return err
		}
	}
	if err := p.refresh(); err != nil {
		return err
	}
	return nil
}

func writePriorityFile(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".priority-*")
	if err != nil {
		return fmt.Errorf("cannot create atomic project priority file: %w", err)
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // successful rename removes the temporary name
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close() //nolint:errcheck // preserve the write failure
		return fmt.Errorf("cannot write project priority: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot close project priority: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("cannot replace project priority: %w", err)
	}
	return nil
}

func (m *ProjectStore) refreshPriority(i int) {
	if m.projects[i].policy == nil {
		return
	}
	if err := m.projects[i].policy.refresh(); err != nil {
		m.projects[i].policy.problem = err.Error()
	}
	m.projects[i].Priority = m.projects[i].policy.last
}

