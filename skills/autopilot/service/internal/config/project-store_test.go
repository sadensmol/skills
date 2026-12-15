package config_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/domain"
)

const projectFile = `{
    "slack_channel": "widgets",
    "linear_team": "ACM",
    "token": "keep-me",
    "repos": [
        {"name": "widgets-app", "default_branch": "main", "deploy": {"manual": "by hand"}},
        {"name": "widgets-api", "default_branch": "main", "deploy": {"manual": "by hand"}, "qa_memory_mb": 64}
    ]
}
`

func storeOf(t *testing.T) (*config.ProjectStore, string) {
	t.Helper()
	folder := writeRegistry(t, validRegistrySettings(), nil)
	path := filepath.Join(folder, ".workspace", "projects", "widgets.json")
	if err := os.WriteFile(path, []byte(projectFile), 0o600); err != nil {
		t.Fatal(err)
	}
	registry, err := config.LoadRegistry(folder)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	return config.NewProjectStore(registry), folder
}

func TestProjectStore_StoreWritesTheFigureAndKeepsTheFile(t *testing.T) {
	store, folder := storeOf(t)

	if err := store.Store("widgets-app", domain.MemoryQA, 320); err != nil {
		t.Fatalf("Store: %v", err)
	}
	if err := store.Store("widgets-api", domain.MemoryTest, 96); err != nil {
		t.Fatalf("Store: %v", err)
	}

	registry, err := config.LoadRegistry(folder)
	if err != nil {
		t.Fatalf("LoadRegistry after Store: %v", err)
	}
	p, _ := registry.Project("widgets")
	app, _ := p.Repo("widgets-app")
	api, _ := p.Repo("widgets-api")
	if app.QAMemoryMB != 320 || api.QAMemoryMB != 64 || api.TestMemoryMB != 96 {
		t.Fatalf("figures = %d, %d, %d; want 320, 64, 96", app.QAMemoryMB, api.QAMemoryMB, api.TestMemoryMB)
	}
	if got := store.Figure("widgets-app", domain.MemoryQA); got != 320 {
		t.Fatalf("Figure = %d, want 320", got)
	}
	raw, err := os.ReadFile(filepath.Join(folder, ".workspace", "projects", "widgets.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{
    "slack_channel": "widgets",
    "linear_team": "ACM",
    "token": "keep-me",
    "repos": [
        {
            "name": "widgets-app",
            "default_branch": "main",
            "deploy": {
                "manual": "by hand"
            },
            "qa_memory_mb": 320
        },
        {
            "name": "widgets-api",
            "default_branch": "main",
            "deploy": {
                "manual": "by hand"
            },
            "qa_memory_mb": 64,
            "test_memory_mb": 96
        }
    ]
}
`
	if string(raw) != want {
		t.Fatalf("file =\n%s\nwant\n%s", raw, want)
	}
}

func TestProjectStore_SetPriorityWritesTheLevel(t *testing.T) {
	store, folder := storeOf(t)

	if err := store.SetPriority("widgets", domain.ProjectHighest); err != nil {
		t.Fatalf("SetPriority: %v", err)
	}

	registry, err := config.LoadRegistry(folder)
	if err != nil {
		t.Fatalf("LoadRegistry after SetPriority: %v", err)
	}
	p, _ := registry.Project("widgets")
	if p.Priority != domain.ProjectHighest {
		t.Fatalf("priority = %s, want highest", p.Priority)
	}
	if got := store.Priorities(); len(got) != 1 || got[0].Priority != domain.ProjectHighest {
		t.Fatalf("Priorities = %v", got)
	}
}

func TestLoadRegistry_RefusesAnUnknownProjectPriority(t *testing.T) {
	folder := writeRegistry(t, validRegistrySettings(), nil)
	path := filepath.Join(folder, ".workspace", "projects", "widgets.json")
	if err := os.WriteFile(path, []byte(`{"slack_channel": "widgets", "linear_team": "ACM", "priority": "top",
"repos": [{"name": "widgets-app", "default_branch": "main", "deploy": {"manual": "by hand"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := config.LoadRegistry(folder); err == nil {
		t.Fatal("LoadRegistry accepted priority top")
	}
}

func TestProjectStore_KeepsLegacyAndScopedTestFiguresSeparate(t *testing.T) {
	t.Parallel()
	store, folder := storeOf(t)
	if store.Figure("widgets-app", domain.MemoryTestStartup) != 0 || store.Figure("widgets-app", domain.MemoryTestRuntime) != 0 {
		t.Fatal("old registry acquired scoped measurements")
	}
	for kind, mb := range map[domain.MemoryKind]int{
		domain.MemoryTest: 2048, domain.MemoryTestStartup: 384, domain.MemoryTestRuntime: 96,
	} {
		if err := store.Store("widgets-app", kind, mb); err != nil {
			t.Fatal(err)
		}
	}
	registry, err := config.LoadRegistry(folder)
	if err != nil {
		t.Fatal(err)
	}
	reloaded := config.NewProjectStore(registry)
	if reloaded.Figure("widgets-app", domain.MemoryTest) != 2048 ||
		reloaded.Figure("widgets-app", domain.MemoryTestStartup) != 384 ||
		reloaded.Figure("widgets-app", domain.MemoryTestRuntime) != 96 ||
		reloaded.Figure("widgets-api", domain.MemoryQA) != 64 {
		t.Fatal("scoped figures changed legacy or other-repo figures")
	}
	if err := store.Store("widgets-app", domain.MemoryTestRuntime, 0); err == nil {
		t.Fatal("zero PSS was accepted as a runtime measurement")
	}
}

func TestProjectStore_OldMixedValuesNeverBecomeRuntimeMeasurements(t *testing.T) {
	t.Parallel()
	store, folder := storeOf(t)
	if err := store.Store("widgets-app", domain.MemoryTest, 2048); err != nil {
		t.Fatal(err)
	}
	registry, err := config.LoadRegistry(folder)
	if err != nil {
		t.Fatal(err)
	}
	project, _ := registry.Project("widgets")
	repo, _ := project.Repo("widgets-app")
	if repo.TestStartupMemoryMB != 0 || repo.TestRuntimeMemoryMB != 0 {
		t.Fatal("legacy mixed memory became precise phase memory")
	}
	raw, err := json.Marshal(repo)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "TestStartupMemoryMB") || strings.Contains(string(raw), "TestRuntimeMemoryMB") {
		t.Fatal("absent phase figures were emitted")
	}
}

func TestLoadRegistry_OptionalPhaseFiguresDefaultOnBadValues(t *testing.T) {
	t.Parallel()
	for _, value := range []string{`null`, `"bad"`, `-1`, `0`, `1.5`, `{}`} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			_, folder := storeOf(t)
			path := filepath.Join(folder, ".workspace", "projects", "widgets.json")
			raw := fmt.Sprintf(`{"slack_channel":"widgets","linear_team":"ACM","repos":[{"name":"widgets-app","default_branch":"main","deploy":{"manual":"by hand"},"test_memory_mb":2048,"test_startup_memory_mb":%s,"test_runtime_memory_mb":%s}]}`, value, value)
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			registry, err := config.LoadRegistry(folder)
			if err != nil {
				t.Fatal(err)
			}
			store := config.NewProjectStore(registry)
			if store.Figure("widgets-app", domain.MemoryTest) != 2048 ||
				store.Figure("widgets-app", domain.MemoryTestStartup) != 0 ||
				store.Figure("widgets-app", domain.MemoryTestRuntime) != 0 {
				t.Fatal("invalid optional figures changed the conservative fallback")
			}
		})
	}
}
