package config_test

import (
	"os"
	"path/filepath"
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
