package config_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sadensmol/autopilot/internal/config"
	"github.com/sadensmol/autopilot/internal/controller/socket"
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

func TestProjectStore_NativeSilentDowngradeIsRefused(t *testing.T) {
	// an issue-only priority request must not silently downgrade another project's durable policy.
	t.Parallel()
	store, folder := storeOf(t)
	if err := store.SetPriority("widgets", domain.ProjectHighest); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, ".workspace", "projects", "widgets.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	response := socket.NewProjectPriorityHandler(store)(context.Background(), socket.Request{
		Verb: socket.VerbProjectPriority, Key: "widgets", Text: "normal",
	})

	if response.Code != socket.CodeError {
		t.Fatalf("silent project downgrade succeeded: code %d, output %q", response.Code, response.Output)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) || store.Priorities()[0].Priority != domain.ProjectHighest {
		t.Fatal("refused downgrade changed persisted or live project priority")
	}
}

func TestProjectStore_ExplicitDowngradeNeedsBothIntentAndReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		intent bool
		reason string
		allowed bool
	}{
		{name: "no intent"},
		{name: "reason alone", reason: "owner lowered this project"},
		{name: "flag alone", intent: true},
		{name: "blank reason", intent: true, reason: "   "},
		{name: "explicit owner intent", intent: true, reason: "owner lowered this project", allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, _ := storeOf(t)
			if err := store.SetPriority("widgets", domain.ProjectHighest); err != nil { t.Fatal(err) }
			response := socket.NewProjectPriorityHandler(store)(context.Background(), socket.Request{
				Key: "widgets", Text: "normal", AllowDowngrade: tc.intent, Reason: tc.reason,
			})
			if tc.allowed {
				if response.Code != socket.CodeOK || store.Priorities()[0].Priority != domain.ProjectNormal {
					t.Fatalf("explicit project downgrade failed: %+v", response)
				}
			} else if response.Code != socket.CodeError || store.Priorities()[0].Priority != domain.ProjectHighest {
				t.Fatalf("incomplete project intent lowered priority: %+v", response)
			}
		})
	}
}

func loadPolicyStore(t *testing.T, folder string) *config.ProjectStore {
	t.Helper()
	registry, err := config.LoadRegistry(folder)
	if err != nil { t.Fatal(err) }
	registry, err = registry.WithProjectPolicies(config.Settings{WorkspaceFolder: folder})
	if err != nil { t.Fatal(err) }
	return config.NewProjectStore(registry)
}

func policyStoreOf(t *testing.T) (*config.ProjectStore, string, string) {
	t.Helper()
	project := validProject("widgets")
	project["priority"] = "highest"
	folder := writeRegistry(t, validRegistrySettings(), map[string]map[string]any{"widgets": project})
	repo := filepath.Join(folder, "widgets-api")
	if err := os.MkdirAll(repo, 0o755); err != nil { t.Fatal(err) }
	if output, err := exec.Command("git", "init", "--quiet", "--initial-branch=main", repo).CombinedOutput(); err != nil {
		t.Fatalf("initialize policy repository: %v: %s", err, output)
	}
	return loadPolicyStore(t, folder), folder, repo
}

func TestProjectStore_RepositoryPrioritySurvivesMigrationRestartAndMeasurements(t *testing.T) {
	t.Parallel()
	store, folder, repo := policyStoreOf(t)
	if got := store.Priorities()[0]; got.Priority != domain.ProjectHighest || !strings.Contains(got.Source, "legacy:") {
		t.Fatalf("legacy priority was not visible: %+v", got)
	}
	if err := store.SetPriority("widgets", domain.ProjectHighest); err != nil { t.Fatal(err) }
	policyPath := filepath.Join(repo, config.ProjectPolicyFile)
	raw := `{"priority":"highest","future_setting":{"keep":true}}`
	if err := os.WriteFile(policyPath, []byte(raw), 0o600); err != nil { t.Fatal(err) }
	stale := validProject("widgets")
	stale["priority"] = "normal"
	stale["private_key_name"] = "preserve-local-data"
	legacyPath := filepath.Join(folder, ".workspace", "projects", "widgets.json")
	writeJSON(t, legacyPath, stale)
	restarted := loadPolicyStore(t, folder)
	realPolicyPath, err := filepath.EvalSymlinks(policyPath)
	if err != nil { t.Fatal(err) }
	if level := restarted.Priorities()[0]; level.Priority != domain.ProjectHighest || level.Source != realPolicyPath || !level.Pending {
		t.Fatalf("stale registry replaced repository priority: %+v", level)
	}
	for _, kind := range []domain.MemoryKind{domain.MemoryQA, domain.MemoryTest, domain.MemoryTestStartup, domain.MemoryTestRuntime} {
		if err := restarted.Store("widgets-api", kind, 128); err != nil { t.Fatal(err) }
	}
	after, err := os.ReadFile(policyPath)
	if err != nil { t.Fatal(err) }
	if string(after) != raw { t.Fatal("local measurements rewrote repository policy") }
	local, err := os.ReadFile(legacyPath)
	if err != nil { t.Fatal(err) }
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(local, &fields); err != nil { t.Fatal(err) }
	if _, exists := fields["priority"]; exists { t.Fatal("migration kept project policy in the local registry") }
	if string(fields["private_key_name"]) != `"preserve-local-data"` { t.Fatal("migration changed unrelated local data") }
	if loadPolicyStore(t, folder).Priorities()[0].Priority != domain.ProjectHighest {
		t.Fatal("restart lost repository priority after measurement updates")
	}
	if err := restarted.SetPriority("widgets", domain.ProjectHigh, config.PriorityChange{AllowDowngrade: true, Reason: "owner changes project policy"}); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(policyPath)
	if err != nil { t.Fatal(err) }
	if !strings.Contains(string(updated), `"future_setting"`) || !strings.Contains(string(updated), `"priority": "high"`) {
		t.Fatal("native policy update lost other repository fields")
	}
	if loadPolicyStore(t, folder).Priorities()[0].Priority != domain.ProjectHigh {
		t.Fatal("restart did not load the explicit repository change")
	}
}

func TestProjectStore_RepositoryPolicyFailureRetainsLastKnownAcrossRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw string
		remove bool
		branch bool
		link bool
	}{
		{name: "malformed JSON", raw: "{"},
		{name: "missing priority", raw: "{}"},
		{name: "invalid priority", raw: `{"priority":"invalid"}`},
		{name: "duplicate priority", raw: `{"priority":"highest","priority":"normal"}`},
		{name: "missing adopted policy", remove: true},
		{name: "run branch source", branch: true},
		{name: "symbolic link source", link: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, folder, repo := policyStoreOf(t)
			if err := store.SetPriority("widgets", domain.ProjectHighest); err != nil { t.Fatal(err) }
			path := filepath.Join(repo, config.ProjectPolicyFile)
			switch {
			case tc.remove:
				if err := os.Remove(path); err != nil { t.Fatal(err) }
			case tc.branch:
				if output, err := exec.Command("git", "-C", repo, "symbolic-ref", "HEAD", "refs/heads/untrusted-run").CombinedOutput(); err != nil {
					t.Fatalf("switch test branch: %v: %s", err, output)
				}
			case tc.link:
				if err := os.Remove(path); err != nil { t.Fatal(err) }
				if err := os.Symlink(filepath.Join(repo, "elsewhere.json"), path); err != nil { t.Fatal(err) }
			default:
				if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil { t.Fatal(err) }
			}
			for _, current := range []*config.ProjectStore{store, loadPolicyStore(t, folder)} {
				level := current.Priorities()[0]
				if level.Priority != domain.ProjectHighest || level.Problem == "" {
					t.Fatalf("invalid policy silently downgraded or hid the source error: %+v", level)
				}
				response := socket.NewProjectPriorityHandler(current)(context.Background(), socket.Request{})
				if response.Code != socket.CodeError || !strings.Contains(response.Output, "highest") {
					t.Fatalf("native read hid the retained policy error: %+v", response)
				}
			}
		})
	}
}

func TestRegistry_RepositoryAutomationPolicyOverridesLocalDefaults(t *testing.T) {
	// repository approval must not disappear or ignore an explicit false when local defaults disagree.
	t.Parallel()
	for _, tc := range []struct {
		name string
		fields string
		local bool
		want [3]bool
		wantErr bool
		remove bool
	}{
		{name: "repository approval", fields: `,"auto_merge":true,"auto_test":true,"auto_fix":true`, want: [3]bool{true, true, true}},
		{name: "explicit refusal", fields: `,"auto_merge":false,"auto_test":false,"auto_fix":false`, local: true},
		{name: "absent keys preserve local approval", local: true, want: [3]bool{true, true, true}},
		{name: "absent keys preserve local refusal"},
		{name: "partial override", fields: `,"auto_merge":false`, local: true, want: [3]bool{false, true, true}},
		{name: "null preserves fallback", fields: `,"auto_merge":null,"auto_test":null,"auto_fix":null`, local: true, want: [3]bool{true, true, true}},
		{name: "invalid approval", fields: `,"auto_merge":"yes"`, wantErr: true},
		{name: "duplicate approval", fields: `,"auto_merge":true,"auto_merge":false`, wantErr: true},
		{name: "retained refusal survives missing policy", fields: `,"auto_merge":false,"auto_test":false,"auto_fix":false`, local: true, remove: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, folder, repo := policyStoreOf(t)
			if tc.remove {
				if err := store.SetPriority("widgets", domain.ProjectHighest); err != nil { t.Fatal(err) }
			}
			project := validProject("widgets")
			for _, key := range []string{"auto_merge", "auto_test", "auto_fix"} {
				project[key] = tc.local
			}
			writeJSON(t, filepath.Join(folder, ".workspace", "projects", "widgets.json"), project)
			if err := os.MkdirAll(filepath.Join(repo, ".autopilot"), 0o755); err != nil { t.Fatal(err) }
			raw := fmt.Sprintf(`{"priority":"highest","future_setting":{"keep":true}%s}`, tc.fields)
			path := filepath.Join(repo, config.ProjectPolicyFile)
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil { t.Fatal(err) }
			for attempt := range 2 {
				registry, err := config.LoadRegistry(folder)
				if err != nil { t.Fatal(err) }
				registry, err = registry.WithProjectPolicies(config.Settings{WorkspaceFolder: folder})
				if tc.wantErr {
					if err == nil { t.Fatal("invalid repository automation policy was ignored") }
					break
				}
				if err != nil { t.Fatal(err) }
				got, _ := registry.Project("widgets")
				if [3]bool{got.AutoMerge, got.AutoTest, got.AutoFix} != tc.want || got.Priority != domain.ProjectHighest {
					t.Fatalf("effective policy = merge:%t test:%t fix:%t priority:%s; want %v highest", got.AutoMerge, got.AutoTest, got.AutoFix, got.Priority, tc.want)
				}
				if !tc.remove || attempt == 0 {
					after, err := os.ReadFile(path)
					if err != nil { t.Fatal(err) }
					if string(after) != raw { t.Fatal("reading policy rewrote portable fields") }
				}
				if tc.remove && attempt == 0 {
					if err := os.Remove(path); err != nil { t.Fatal(err) }
				}
			}
		})
	}
}

func TestProjectStore_RepositoryAuthorityRejectsAmbiguityAndPathEscape(t *testing.T) {
	t.Parallel()
	_, folder := storeOf(t)
	registry, err := config.LoadRegistry(folder)
	if err != nil { t.Fatal(err) }
	if _, err := registry.WithProjectPolicies(config.Settings{WorkspaceFolder: folder}); err == nil {
		t.Fatal("multiple registered repositories silently selected a policy source")
	}
	_, single, _ := policyStoreOf(t)
	registry, err = config.LoadRegistry(single)
	if err != nil { t.Fatal(err) }
	if _, err := registry.WithProjectPolicies(config.Settings{
		WorkspaceFolder: single, RepoPaths: map[string]string{"widgets-api": "../outside"},
	}); err == nil {
		t.Fatal("project policy accepted a repository outside the workspace")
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
