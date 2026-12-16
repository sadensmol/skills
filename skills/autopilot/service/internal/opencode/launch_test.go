package opencode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/opencode"
)

const (
	sessionDir = "/work/runs/ACM-7"
	runPrompt  = "/autopilot run ACM-7"
	newSession = "ses_new"
)

type request struct {
	Method, Path, Directory, User, Password, Body string
}

// fakeServer answers the routes of a private OpenCode 2.5.1 server that a launch uses.
type fakeServer struct {
	t *testing.T
	// defaultAgents are the default_agent values of the config documents, in order; "" is a document without one.
	defaultAgents []string
	// coldReads is how many agent reads answer 404 before the agents are loaded.
	coldReads int
	agents    []string
	// coldCommandReads is how many command lists come before the commands are loaded.
	coldCommandReads int
	commands         []string
	promptReply      int
	commandReply     int
	deleteReply      int
	// notSignedIn makes the sign-in check of the machine fail
	notSignedIn bool
	// noTable makes the per-role model table unreadable
	noTable bool
	// noFollow leaves the provider-follow plugin out of the plugin list; failedFollow lists it as failed
	noFollow, failedFollow bool
	// coldPluginReads is how many plugin lists are empty before the location loads its plugins.
	coldPluginReads int

	mu       sync.Mutex
	requests []request
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	require.NoError(f.t, err)
	user, password, _ := r.BasicAuth()
	f.mu.Lock()
	f.requests = append(f.requests, request{Method: r.Method, Path: r.URL.Path, Directory: r.Header.Get("x-opencode-directory"), User: user, Password: password, Body: string(body)}) // pragma: allowlist secret
	reads, commandReads, pluginReads := 0, 0, 0
	for _, q := range f.requests {
		if q.Path == "/api/plugin" {
			pluginReads++
		}
		if strings.HasPrefix(q.Path, "/api/agent/") {
			reads++
		}
		if q.Path == "/api/command" {
			commandReads++
		}
	}
	f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/plugin":
		plugins := []map[string]any{}
		if pluginReads > f.coldPluginReads {
			plugins = append(plugins, map[string]any{"id": "opencode.agent", "state": map[string]any{"status": "active"}})
			status := "active"
			if f.failedFollow {
				status = "failed"
			}
			if !f.noFollow {
				plugins = append(plugins, map[string]any{"id": opencode.ProviderFollowPlugin, "state": map[string]any{"status": status}})
			}
		}
		f.write(w, http.StatusOK, map[string]any{"location": map[string]any{"directory": sessionDir}, "data": plugins})
	case r.Method == http.MethodGet && r.URL.Path == "/api/config":
		var docs []map[string]any
		for _, agent := range f.defaultAgents {
			info := map[string]any{}
			if agent != "" {
				info["default_agent"] = agent
			}
			docs = append(docs, map[string]any{"type": "document", "path": "/x/opencode.jsonc", "info": info})
		}
		docs = append(docs, map[string]any{"type": "directory", "path": "/x"})
		f.write(w, http.StatusOK, docs)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/agent/"):
		agent := strings.TrimPrefix(r.URL.Path, "/api/agent/")
		loaded := reads > f.coldReads
		for _, a := range f.agents {
			if loaded && a == agent {
				f.write(w, http.StatusOK, map[string]any{"location": map[string]any{"directory": sessionDir}, "data": map[string]any{"id": agent, "name": agent}})
				return
			}
		}
		f.write(w, http.StatusNotFound, map[string]any{"error": "agent not found"})
	case r.Method == http.MethodGet && r.URL.Path == "/api/command":
		commands := []map[string]any{}
		if commandReads > f.coldCommandReads {
			for _, c := range f.commands {
				commands = append(commands, map[string]any{"name": c, "description": c})
			}
		}
		f.write(w, http.StatusOK, map[string]any{"location": map[string]any{"directory": sessionDir}, "data": commands})
	case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/api/session/%s/command", newSession):
		if f.commandReply != 0 {
			f.write(w, f.commandReply, map[string]any{"error": "rejected"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && r.URL.Path == fmt.Sprintf("/api/session/%s", newSession):
		if f.deleteReply != 0 {
			f.write(w, f.deleteReply, map[string]any{"error": "rejected"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && r.URL.Path == "/api/session":
		f.write(w, http.StatusOK, map[string]any{"data": map[string]any{"id": newSession}})
	case r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/api/session/%s/prompt", newSession):
		if f.promptReply != 0 {
			f.write(w, f.promptReply, map[string]any{"error": "rejected"})
			return
		}
		f.write(w, http.StatusOK, map[string]any{"data": map[string]any{"id": "msg_1", "sessionID": newSession, "type": "user", "delivery": "steer"}})
	default:
		f.write(w, http.StatusNotFound, map[string]any{"error": "no route"})
	}
}

func (f *fakeServer) write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	require.NoError(f.t, json.NewEncoder(w).Encode(body))
}

func (f *fakeServer) calls() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request{}, f.requests...)
}

// launch is one Launch with the fake server; it records the server start, the stop and the terminal.
type launch struct {
	url       string
	serverEnv []string
	stopped   bool
	argv      []string
	execEnv   []string
	lease     *os.File
	// signedIn holds the providers whose sign-in the launch checked
	signedIn []string
}

func run(t *testing.T, fake *fakeServer, d opencode.LaunchData) (*launch, error) {
	t.Helper()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	lease, err := os.CreateTemp(t.TempDir(), "lease")
	require.NoError(t, err)
	t.Cleanup(func() { lease.Close() })
	got := &launch{url: server.URL}
	l := opencode.Launcher{
		Dir: sessionDir,
		Env: []string{"AUTOPILOT_HARNESS=opencode", "OPENCODE_CONFIG_CONTENT=" + opencode.AllowAll, "OPENCODE_PASSWORD=inherited", opencode.PromptEnv + "=inherited"},
		StartServer: func(_ context.Context, env []string) (opencode.Server, error) {
			got.serverEnv = env
			return opencode.Server{URL: server.URL, Lease: lease, Stop: func() { got.stopped = true }}, nil
		},
		Exec: func(argv, env []string, l *os.File) error {
			got.argv, got.execEnv, got.lease = argv, env, l
			return nil
		},
		Client:       server.Client(),
		Poll:         time.Millisecond,
		LoadWait:     500 * time.Millisecond,
		PluginSettle: 50 * time.Millisecond,
		SignedIn: func(_ context.Context, provider string) error {
			got.signedIn = append(got.signedIn, provider)
			if fake.notSignedIn {
				return fmt.Errorf("OpenCode is not signed in to %s here", provider)
			}
			return nil
		},
		Providers: func() (opencode.Providers, error) {
			if fake.noTable {
				return nil, errors.New("the per-role model table is missing")
			}
			return opencode.ReadProviders(repoTable)
		},
	}
	return got, l.Launch(t.Context(), d)
}

func envValue(env []string, key string) (string, bool) {
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

func routes(calls []request) []string {
	var out []string
	for _, c := range calls {
		out = append(out, fmt.Sprintf("%s %s", c.Method, c.Path))
	}
	return out
}

func TestLaunch_NewSession_WaitsForTheAgentAndTheCommandThenRunsTheCommandInIt(t *testing.T) {
	fake := &fakeServer{t: t, defaultAgents: []string{"main", ""}, agents: []string{"main"}, coldReads: 2,
		commands: []string{"autopilot"}, coldCommandReads: 1}

	got, err := run(t, fake, opencode.LaunchData{Prompt: runPrompt})

	require.NoError(t, err)
	calls := fake.calls()
	require.Equal(t, []string{
		"GET /api/config",
		"GET /api/agent/main", "GET /api/agent/main", "GET /api/agent/main",
		"GET /api/command", "GET /api/command",
		"POST /api/session",
		"POST /api/session/ses_new/command",
	}, routes(calls))
	require.JSONEq(t, `{"agent":"main","location":{"directory":"/work/runs/ACM-7"}}`, calls[6].Body)
	require.JSONEq(t, `{"name":"autopilot","text":"run ACM-7"}`, calls[7].Body)
	password, ok := envValue(got.serverEnv, "OPENCODE_PASSWORD")
	require.True(t, ok)
	require.GreaterOrEqual(t, len(password), 32)
	for _, c := range calls {
		require.Equal(t, sessionDir, c.Directory)
		require.Equal(t, "opencode", c.User)
		require.Equal(t, password, c.Password)
	}
	require.Equal(t, []string{"opencode", "--server", got.url, "--auto", "--session", newSession}, got.argv)
	require.Equal(t, got.serverEnv, got.execEnv)
	overlay, _ := envValue(got.execEnv, "OPENCODE_CONFIG_CONTENT")
	require.Equal(t, opencode.AllowAll, overlay)
	prompt, _ := envValue(got.execEnv, opencode.PromptEnv)
	require.Equal(t, runPrompt, prompt)
	require.NotNil(t, got.lease)
	require.False(t, got.stopped)
}

func TestLaunch_NewSession_SplitsTheCommandAsTheTerminalDoes(t *testing.T) {
	cases := map[string]struct {
		prompt, command, want string
	}{
		"control room":         {prompt: "/autopilot", command: "autopilot", want: `{"name":"autopilot","text":""}`},
		"run":                  {prompt: "/autopilot run ACM-7", command: "autopilot", want: `{"name":"autopilot","text":"run ACM-7"}`},
		"spaces and tab":       {prompt: "/autopilot\t run  ACM-7 ", command: "autopilot", want: `{"name":"autopilot","text":"run  ACM-7"}`},
		"namespaced arguments": {prompt: "/review-x a/b c", command: "review-x", want: `{"name":"review-x","text":"a/b c"}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeServer{t: t, agents: []string{"main"}, commands: []string{"other", c.command}}

			_, err := run(t, fake, opencode.LaunchData{Agent: "main", Prompt: c.prompt})

			require.NoError(t, err)
			calls := fake.calls()
			last := calls[len(calls)-1]
			require.Equal(t, "POST /api/session/ses_new/command", fmt.Sprintf("%s %s", last.Method, last.Path))
			require.JSONEq(t, c.want, last.Body)
		})
	}
}

func TestLaunch_NewSession_PlainTextGoesToThePrompt(t *testing.T) {
	for name, prompt := range map[string]string{
		"text":       "continue the run",
		"bare slash": "/ continue",
		"inner path": "read /etc/shells",
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeServer{t: t, agents: []string{"main"}}

			_, err := run(t, fake, opencode.LaunchData{Agent: "main", Prompt: prompt})

			require.NoError(t, err)
			require.Equal(t, []string{"GET /api/agent/main", "POST /api/session", "POST /api/session/ses_new/prompt"}, routes(fake.calls()))
			body, err := json.Marshal(map[string]string{"text": prompt})
			require.NoError(t, err)
			require.JSONEq(t, string(body), fake.calls()[2].Body)
		})
	}
}

func TestLaunch_NewSession_SendsTheModelOfTheProfile(t *testing.T) {
	cases := map[string]struct {
		model string
		want  string
	}{
		"openai":          {model: "openai/gpt-6.1-sol#high", want: `{"providerID":"openai","id":"gpt-6.1-sol","variant":"high"}`},
		"openai planning": {model: "openai/gpt-6.3-astra#medium", want: `{"providerID":"openai","id":"gpt-6.3-astra","variant":"medium"}`},
		"google":          {model: "google-ai-plan/gemini-3.5-flash-lite#low", want: `{"providerID":"google-ai-plan","id":"gemini-3.5-flash-lite","variant":"low"}`},
		"no variant":      {model: "openrouter/vendor/model-x", want: `{"providerID":"openrouter","id":"vendor/model-x"}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeServer{t: t, agents: []string{"main"}, commands: []string{"autopilot"}}

			_, err := run(t, fake, opencode.LaunchData{Agent: "main", Model: c.model, Prompt: runPrompt})

			require.NoError(t, err)
			calls := fake.calls()
			require.Equal(t, "/api/agent/main", calls[0].Path, "a named agent needs no config read")
			var body struct {
				Agent string          `json:"agent"`
				Model json.RawMessage `json:"model"`
			}
			require.Equal(t, "/api/session", calls[2].Path)
			require.NoError(t, json.Unmarshal([]byte(calls[2].Body), &body))
			require.Equal(t, "main", body.Agent)
			require.JSONEq(t, c.want, string(body.Model))
		})
	}
}

func TestLaunch_NewSession_ConfigWithoutADefaultAgentWaitsForTheBuiltInOne(t *testing.T) {
	fake := &fakeServer{t: t, defaultAgents: []string{""}, agents: []string{"build"}, commands: []string{"autopilot"}}

	_, err := run(t, fake, opencode.LaunchData{Prompt: runPrompt})

	require.NoError(t, err)
	require.Equal(t, "/api/agent/build", fake.calls()[1].Path)
}

func TestLaunch_NewSession_LaterConfigDocumentNamesTheDefaultAgent(t *testing.T) {
	fake := &fakeServer{t: t, defaultAgents: []string{"main", "planning"}, agents: []string{"main", "planning"}, commands: []string{"autopilot"}}

	_, err := run(t, fake, opencode.LaunchData{Prompt: runPrompt})

	require.NoError(t, err)
	require.JSONEq(t, `{"agent":"planning","location":{"directory":"/work/runs/ACM-7"}}`, fake.calls()[3].Body)
}

func TestLaunch_ExistingSession_OpensItWithoutAPrompt(t *testing.T) {
	fake := &fakeServer{t: t}

	got, err := run(t, fake, opencode.LaunchData{Session: "ses_old"})

	require.NoError(t, err)
	require.Empty(t, fake.calls())
	require.Equal(t, []string{"--auto", "--session", "ses_old"}, got.argv[3:])
	_, ok := envValue(got.execEnv, opencode.PromptEnv)
	require.False(t, ok)
	password, ok := envValue(got.execEnv, "OPENCODE_PASSWORD")
	require.True(t, ok)
	require.NotEqual(t, "inherited", password)
}

func TestLaunch_TheTerminalGetsEachVariableOnce(t *testing.T) {
	got, err := run(t, &fakeServer{t: t, agents: []string{"main"}, commands: []string{"autopilot"}}, opencode.LaunchData{Agent: "main", Prompt: runPrompt})

	require.NoError(t, err)
	seen := map[string]int{}
	for _, e := range got.execEnv {
		key, _, _ := strings.Cut(e, "=")
		seen[key]++
	}
	require.Equal(t, 1, seen["OPENCODE_PASSWORD"])
	require.Equal(t, 1, seen[opencode.PromptEnv])
	prompt, _ := envValue(got.execEnv, opencode.PromptEnv)
	require.Equal(t, runPrompt, prompt)
}

func TestLaunch_FailureBeforeTheTerminalStopsTheServer(t *testing.T) {
	cases := map[string]struct {
		fake *fakeServer
		d    opencode.LaunchData
		want string
		// deleted is whether the launch deleted the session it made
		deleted bool
	}{
		"agent never loads": {
			fake: &fakeServer{defaultAgents: []string{"main"}, commands: []string{"autopilot"}},
			d:    opencode.LaunchData{Prompt: runPrompt},
			want: "did not load agent main",
		},
		"command never loads": {
			fake: &fakeServer{agents: []string{"main"}, commands: []string{"other"}},
			d:    opencode.LaunchData{Agent: "main", Prompt: runPrompt},
			want: "did not load command /autopilot",
		},
		"command rejected": {
			fake:    &fakeServer{agents: []string{"main"}, commands: []string{"autopilot"}, commandReply: http.StatusInternalServerError},
			d:       opencode.LaunchData{Agent: "main", Prompt: runPrompt},
			want:    "cannot run the first command",
			deleted: true,
		},
		"prompt rejected": {
			fake:    &fakeServer{defaultAgents: []string{"main"}, agents: []string{"main"}, promptReply: http.StatusBadRequest},
			d:       opencode.LaunchData{Prompt: "continue the run"},
			want:    "cannot send the first prompt",
			deleted: true,
		},
		"bad model": {
			fake: &fakeServer{agents: []string{"main"}, commands: []string{"autopilot"}},
			d:    opencode.LaunchData{Agent: "main", Model: "gpt-6.1-sol", Prompt: runPrompt},
			want: "not provider/model#variant",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			c.fake.t = t

			got, err := run(t, c.fake, c.d)

			require.ErrorContains(t, err, c.want)
			require.True(t, got.stopped)
			require.Nil(t, got.argv)
			calls := routes(c.fake.calls())
			if c.deleted {
				require.Equal(t, "DELETE /api/session/ses_new", calls[len(calls)-1])
			} else {
				require.NotContains(t, calls, "POST /api/session")
			}
		})
	}
}

func TestLaunch_FailedDeleteIsReportedWithTheFailedCommand(t *testing.T) {
	fake := &fakeServer{t: t, agents: []string{"main"}, commands: []string{"autopilot"},
		commandReply: http.StatusInternalServerError, deleteReply: http.StatusInternalServerError}

	got, err := run(t, fake, opencode.LaunchData{Agent: "main", Prompt: runPrompt})

	require.ErrorContains(t, err, "cannot run the first command")
	require.ErrorContains(t, err, "cannot delete the session without its first prompt")
	require.True(t, got.stopped)
}

func TestLaunch_NeedsEitherAPromptOrASession(t *testing.T) {
	for name, d := range map[string]opencode.LaunchData{
		"neither": {},
		"both":    {Prompt: runPrompt, Session: "ses_old"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := run(t, &fakeServer{t: t}, d)

			require.Error(t, err)
			require.Nil(t, got.serverEnv)
		})
	}
}

const google = "google-ai-plan"

// repoTable is the one per-role model table of the skills repository.
var repoTable = filepath.Join("..", "..", "..", "..", "..", "harness", "opencode", "provider-models.json")

// wantOverlay is the allow-all overlay with the default and the small model of the table entry of provider, read
// with no code of the package; agents get no entry.
func wantOverlay(t *testing.T, provider string) string {
	t.Helper()
	data, err := os.ReadFile(repoTable)
	require.NoError(t, err)
	var table map[string]struct {
		ProviderID string `json:"providerID"`
		Model      string `json:"model"`
		SmallModel string `json:"small_model"`
	}
	require.NoError(t, json.Unmarshal(data, &table))
	for _, e := range table {
		if e.ProviderID != provider {
			continue
		}
		want, err := json.Marshal(map[string]any{
			"permissions": []map[string]string{{"action": "*", "resource": "*", "effect": "allow"}},
			"model":       e.Model,
			"small_model": e.SmallModel,
		})
		require.NoError(t, err)
		return string(want)
	}
	t.Fatalf("the table has no entry for %s", provider)
	return ""
}

func TestReadProviders_RefusesAnInvalidEntry(t *testing.T) {
	cases := map[string]struct{ table, want string }{
		"no models":        {table: `{"x":{"providerID":"x"}}`, want: "entry x needs providerID, and model or inherit"},
		"another inherits": {table: `{"x":{"providerID":"x","inherit":true}}`, want: "entry x: only openai inherits the owner's config"},
		"openai does not":  {table: `{"openai":{"providerID":"openai","model":"openai/m"}}`, want: "entry openai: only openai inherits the owner's config"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "provider-models.json")
			require.NoError(t, os.WriteFile(path, []byte(c.table), 0o600))

			_, err := opencode.ReadProviders(path)

			require.ErrorContains(t, err, c.want)
		})
	}
}

func TestLoadProviders_ReadsTheFileOfTheEnvironment(t *testing.T) {
	t.Setenv(opencode.ProvidersEnv, repoTable)

	providers, err := opencode.LoadProviders()

	require.NoError(t, err)
	require.NoError(t, providers.Check(google))
}

func TestLaunch_GoogleProvider_RunsEveryRoleOnItsGoogleModel(t *testing.T) {
	fake := &fakeServer{t: t, defaultAgents: []string{"main"}, agents: []string{"main"}, commands: []string{"autopilot"}}

	got, err := run(t, fake, opencode.LaunchData{Provider: google, Prompt: runPrompt})

	require.NoError(t, err)
	require.Equal(t, []string{google}, got.signedIn)
	calls := fake.calls()
	require.Equal(t, "GET /api/plugin", fmt.Sprintf("%s %s", calls[0].Method, calls[0].Path))
	require.Equal(t, "POST /api/session", fmt.Sprintf("%s %s", calls[4].Method, calls[4].Path))
	require.JSONEq(t, `{"agent":"main","model":{"providerID":"google-ai-plan","id":"gemini-4-neon","variant":"high"},"location":{"directory":"/work/runs/ACM-7"}}`, calls[4].Body)
	overlay, _ := envValue(got.execEnv, "OPENCODE_CONFIG_CONTENT")
	require.JSONEq(t, wantOverlay(t, google), overlay)
	serverOverlay, _ := envValue(got.serverEnv, "OPENCODE_CONFIG_CONTENT")
	require.JSONEq(t, wantOverlay(t, google), serverOverlay)
	overlays := 0
	for _, e := range got.execEnv {
		if strings.HasPrefix(e, "OPENCODE_CONFIG_CONTENT=") {
			overlays++
		}
	}
	require.Equal(t, 1, overlays)
}

func TestLaunch_GoogleProvider_ExplicitModelWins(t *testing.T) {
	fake := &fakeServer{t: t, agents: []string{"main"}, commands: []string{"autopilot"}}

	_, err := run(t, fake, opencode.LaunchData{Provider: google, Agent: "main", Model: "google-ai-plan/gemini-3.5-flash-lite#low", Prompt: runPrompt})

	require.NoError(t, err)
	require.JSONEq(t, `{"agent":"main","model":{"providerID":"google-ai-plan","id":"gemini-3.5-flash-lite","variant":"low"},"location":{"directory":"/work/runs/ACM-7"}}`, fake.calls()[3].Body)
}

func TestLaunch_GoogleProvider_ResumeKeepsTheSessionModelAndGetsTheOverlay(t *testing.T) {
	fake := &fakeServer{t: t}

	got, err := run(t, fake, opencode.LaunchData{Provider: google, Session: "ses_old"})

	require.NoError(t, err)
	require.Equal(t, []string{"GET /api/plugin"}, routes(fake.calls()))
	require.Equal(t, []string{"--auto", "--session", "ses_old"}, got.argv[3:])
	overlay, _ := envValue(got.execEnv, "OPENCODE_CONFIG_CONTENT")
	require.JSONEq(t, wantOverlay(t, google), overlay)
	require.Equal(t, []string{google}, got.signedIn)
}

func TestLaunch_OpenAIProvider_KeepsTheOwnersConfig(t *testing.T) {
	// the owner's config needs no table: an unreadable one changes nothing
	for name, provider := range map[string]string{"no provider": "", "openai": opencode.ProviderOpenAI} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeServer{t: t, defaultAgents: []string{"main"}, agents: []string{"main"}, commands: []string{"autopilot"}, noTable: true}

			got, err := run(t, fake, opencode.LaunchData{Provider: provider, Prompt: runPrompt})

			require.NoError(t, err)
			require.Empty(t, got.signedIn)
			// the owner's config needs no provider-follow plugin either
			require.NotContains(t, routes(fake.calls()), "GET /api/plugin")
			require.JSONEq(t, `{"agent":"main","location":{"directory":"/work/runs/ACM-7"}}`, fake.calls()[3].Body)
			overlay, _ := envValue(got.execEnv, "OPENCODE_CONFIG_CONTENT")
			require.Equal(t, opencode.AllowAll, overlay)
		})
	}
}

func TestLaunch_ProviderFailuresStartNoServer(t *testing.T) {
	cases := map[string]struct {
		fake     *fakeServer
		provider string
		want     string
	}{
		"not signed in":    {fake: &fakeServer{notSignedIn: true}, provider: google, want: "not signed in to google-ai-plan"},
		"unknown provider": {fake: &fakeServer{}, provider: "anthropic", want: `no models for the OpenCode provider "anthropic": use google-ai-plan or openai`},
		"no table":         {fake: &fakeServer{noTable: true}, provider: google, want: "the per-role model table is missing"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			c.fake.t = t

			got, err := run(t, c.fake, opencode.LaunchData{Provider: c.provider, Prompt: runPrompt})

			require.ErrorContains(t, err, c.want)
			require.Nil(t, got.serverEnv)
			require.Nil(t, got.argv)
		})
	}
}

func TestLaunch_GoogleProvider_WaitsForTheColdPluginList(t *testing.T) {
	fake := &fakeServer{t: t, agents: []string{"main"}, commands: []string{"autopilot"}, coldPluginReads: 2}

	_, err := run(t, fake, opencode.LaunchData{Provider: google, Agent: "main", Prompt: runPrompt})

	require.NoError(t, err)
	require.Equal(t, []string{"GET /api/plugin", "GET /api/plugin", "GET /api/plugin"}, routes(fake.calls())[:3])
}

func TestLaunch_GoogleProvider_WithoutProviderFollowStartsNoSession(t *testing.T) {
	cases := map[string]*fakeServer{
		"not listed":     {noFollow: true},
		"failed to load": {failedFollow: true},
	}
	for name, fake := range cases {
		t.Run(name, func(t *testing.T) {
			fake.t, fake.agents, fake.commands = t, []string{"main"}, []string{"autopilot"}

			got, err := run(t, fake, opencode.LaunchData{Provider: google, Agent: "main", Prompt: runPrompt})

			require.EqualError(t, err, "the OpenCode plugin provider-follow is not loaded at /work/runs/ACM-7, so the subagents of a google-ai-plan pane would run on another provider: run harness/opencode/install.sh, then start again")
			require.True(t, got.stopped)
			require.Nil(t, got.argv)
			for _, c := range fake.calls() {
				require.Equal(t, "GET /api/plugin", fmt.Sprintf("%s %s", c.Method, c.Path))
			}
		})
	}
}
