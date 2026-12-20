package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
	"github.com/sadensmol/autopilot/internal/domain"
)

// QAMemoryKey and TestMemoryKey are the repo keys of the measured memory figures in a project file, and
// ProjectPriorityKey is the key of the project priority.
const (
	QAMemoryKey        = "qa_memory_mb"
	TestMemoryKey      = "test_memory_mb"
	TestStartupMemoryKey = "test_startup_memory_mb"
	TestRuntimeMemoryKey = "test_runtime_memory_mb"
	ProjectPriorityKey = "priority"
)

type ProjectStore struct {
	mu       sync.Mutex
	projects []Project
}

func NewProjectStore(r Registry) *ProjectStore {
	store := &ProjectStore{projects: slices.Clone(r.Projects)}
	for i := range store.projects {
		if store.projects[i].policy != nil {
			policy := *store.projects[i].policy
			store.projects[i].policy = &policy
		}
	}
	return store
}

// ProjectLoad is what the resource watch needs of a project.
type ProjectLoad struct {
	Priority domain.ProjectPriority
	Repos    []string
}

// Project returns the priority and the repo names of the project of a Slack channel.
func (m *ProjectStore) Project(channel string) (ProjectLoad, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.projects {
		p := m.projects[i]
		if p.SlackChannel != channel {
			continue
		}
		m.refreshPriority(i)
		p = m.projects[i]
		load := ProjectLoad{Priority: p.Priority}
		for _, r := range p.Repos {
			load.Repos = append(load.Repos, r.Name)
		}
		return load, true
	}
	return ProjectLoad{}, false
}

// Priorities lists each project's Slack channel with its priority, in the order of the registry.
func (m *ProjectStore) Priorities() []ProjectLevel {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ProjectLevel, 0, len(m.projects))
	for i := range m.projects {
		m.refreshPriority(i)
		p := m.projects[i]
		level := ProjectLevel{Project: p.SlackChannel, Priority: p.Priority, Source: p.File}
		if p.policy != nil {
			level.Source, level.Problem, level.Pending = p.policy.source, p.policy.problem, p.policy.pending
		}
		out = append(out, level)
	}
	return out
}

// ProjectLevel is the priority of one project.
type ProjectLevel struct {
	Project  string
	Priority domain.ProjectPriority
	Source string
	Problem string
	Pending bool
}

type PriorityChange struct {
	AllowDowngrade bool
	Reason string
	Session string
	RequestID int64
}

func (m *ProjectStore) SetPriority(channel string, priority domain.ProjectPriority, changes ...PriorityChange) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.projects, func(p Project) bool { return p.SlackChannel == channel })
	if i < 0 {
		return fmt.Errorf("project %s is not in the registry", channel)
	}
	m.refreshPriority(i)
	if len(changes) > 1 {
		return errors.New("only one project priority change intent is allowed")
	}
	if m.projects[i].Priority.Before(priority) &&
		(len(changes) != 1 || !changes[0].AllowDowngrade || strings.TrimSpace(changes[0].Reason) == "" ||
			len(changes[0].Reason) > 240 || strings.ContainsAny(changes[0].Reason, "\r\n")) {
		return errors.New("lowering project priority requires --allow-downgrade and a nonempty --reason")
	}
	old := m.projects[i].Priority
	source := m.projects[i].File
	if policy := m.projects[i].policy; policy != nil {
		if policy.problem != "" {
			return fmt.Errorf("cannot change project priority: %s", policy.problem)
		}
		if err := policy.write(priority); err != nil {
			return err
		}
		source = policy.source
	} else {
		value, err := json.Marshal(priority.String())
		if err != nil {
			return fmt.Errorf("cannot write the priority of %s: %w", channel, err)
		}
		err = editProjectFile(m.projects[i].File, func(top []pair) ([]pair, error) {
			return setKey(top, ProjectPriorityKey, value), nil
		})
		if err != nil {
			return err
		}
	}
	m.projects = slices.Clone(m.projects)
	m.projects[i].Priority = priority
	var change PriorityChange
	if len(changes) == 1 {
		change = changes[0]
	}
	log.Info().Ctx(context.Background()).Msgf("project priority changed project=%s old=%s new=%s source=%s reason_sha256=%x caller_session_sha256=%x request=%d", channel, old, priority, source, sha256.Sum256([]byte(change.Reason)), sha256.Sum256([]byte(change.Session)), change.RequestID)
	return nil
}

// Figure returns the measured figure of a repo in MB; zero when it is not measured yet.
func (m *ProjectStore) Figure(repo string, kind domain.MemoryKind) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.projects {
		if r, ok := p.Repo(repo); ok {
			switch kind {
			case domain.MemoryTest:
				return r.TestMemoryMB
			case domain.MemoryTestStartup:
				return r.TestStartupMemoryMB
			case domain.MemoryTestRuntime:
				return r.TestRuntimeMemoryMB
			case domain.MemoryQA:
				return r.QAMemoryMB
			}
			return 0
		}
	}
	return 0
}

// Store writes the figure of a repo into its project file and keeps it for Figure.
func (m *ProjectStore) Store(repo string, kind domain.MemoryKind, mb int) error {
	if mb <= 0 {
		return errors.New("memory figure must be positive")
	}
	var key string
	switch kind {
	case domain.MemoryQA:
		key = QAMemoryKey
	case domain.MemoryTest:
		key = TestMemoryKey
	case domain.MemoryTestStartup:
		key = TestStartupMemoryKey
	case domain.MemoryTestRuntime:
		key = TestRuntimeMemoryKey
	default:
		return errors.New("unknown memory kind")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for pi, p := range m.projects {
		ri := slices.IndexFunc(p.Repos, func(r Repo) bool { return r.Name == repo })
		if ri < 0 {
			continue
		}
		if err := editProjectFile(p.File, func(top []pair) ([]pair, error) { return setRepoKey(top, repo, key, mb) }); err != nil {
			return err
		}
		// the projects share their slices with the registry, so the change gets its own copies
		repos := slices.Clone(p.Repos)
		switch kind {
		case domain.MemoryTest:
			repos[ri].TestMemoryMB = mb
		case domain.MemoryTestStartup:
			repos[ri].TestStartupMemoryMB = mb
		case domain.MemoryTestRuntime:
			repos[ri].TestRuntimeMemoryMB = mb
		case domain.MemoryQA:
			repos[ri].QAMemoryMB = mb
		}
		m.projects = slices.Clone(m.projects)
		m.projects[pi].Repos = repos
		return nil
	}
	return fmt.Errorf("repo %s is in no project file", repo)
}

// pair is one key of a JSON object, with its value as it is in the file.
type pair struct {
	key   string
	value json.RawMessage
}

// editProjectFile changes the top keys of a project file with edit and keeps the rest of the file as it is.
func editProjectFile(path string, edit func([]pair) ([]pair, error)) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", path, err)
	}
	top, err := pairsOf(raw)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", path, err)
	}
	if top, err = edit(top); err != nil {
		return fmt.Errorf("cannot change %s: %w", path, err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, encodePairs(top), "", indentOf(raw)); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if bytes.HasSuffix(raw, []byte("\n")) {
		out.WriteByte('\n')
	}
	return replaceFile(path, out.Bytes())
}

// setRepoKey sets key of the repo named repo to a whole number.
func setRepoKey(top []pair, repo, key string, value int) ([]pair, error) {
	i := slices.IndexFunc(top, func(p pair) bool { return p.key == "repos" })
	if i < 0 {
		return nil, errors.New("key repos is missing")
	}
	var repos []json.RawMessage
	if err := json.Unmarshal(top[i].value, &repos); err != nil {
		return nil, errors.New("key repos must be a list")
	}
	found := false
	for ri, item := range repos {
		fields, err := pairsOf(item)
		if err != nil {
			return nil, fmt.Errorf("key repos[%d] must be an object", ri)
		}
		ni := slices.IndexFunc(fields, func(p pair) bool { return p.key == "name" })
		var name string
		if ni < 0 || json.Unmarshal(fields[ni].value, &name) != nil || name != repo {
			continue
		}
		repos[ri] = encodePairs(setKey(fields, key, json.RawMessage(strconv.Itoa(value))))
		found = true
	}
	if !found {
		return nil, fmt.Errorf("repo %s is missing", repo)
	}
	list := make([][]byte, len(repos))
	for ri, item := range repos {
		list[ri] = item
	}
	top[i].value = slices.Concat([]byte("["), bytes.Join(list, []byte(",")), []byte("]"))
	return top, nil
}

// setKey replaces the value of key, or adds key at the end.
func setKey(pairs []pair, key string, value json.RawMessage) []pair {
	if i := slices.IndexFunc(pairs, func(p pair) bool { return p.key == key }); i >= 0 {
		pairs[i].value = value
		return pairs
	}
	return append(pairs, pair{key: key, value: value})
}

func pairsOf(raw []byte) ([]pair, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("not valid JSON: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object")
	}
	var out []pair
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("not valid JSON: %w", err)
		}
		key, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, fmt.Errorf("not valid JSON: %w", err)
		}
		out = append(out, pair{key: key, value: value})
	}
	return out, nil
}

func encodePairs(pairs []pair) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(p.key) //nolint:errcheck // a string always marshals
		b.Write(key)
		b.WriteByte(':')
		b.Write(p.value)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// indentOf is the indent of the first indented line of a JSON file; two spaces when it has none.
func indentOf(raw []byte) string {
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed != "" && len(trimmed) < len(line) {
			return line[:len(line)-len(trimmed)]
		}
	}
	return "  "
}

// replaceFile writes data next to path and renames it over path, so a reader never sees half a file; the mode stays.
func replaceFile(path string, data []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), fmt.Sprintf(".%s-*", filepath.Base(path)))
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after the rename; only a failed write leaves it
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // the write error is the one to report
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		tmp.Close() //nolint:errcheck,gosec // the chmod error is the one to report
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	return nil
}
