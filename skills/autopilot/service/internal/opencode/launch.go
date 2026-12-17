package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"
)

// PromptEnv names the first prompt of a pane in the environment of its terminal and of its private server: the
// out of memory guard of the box finds the control room by it.
const PromptEnv = "AUTOPILOT_OPENCODE_PROMPT"

// fallbackAgent is the agent of OpenCode when the owner's config names no default agent.
const fallbackAgent = "build"

// removeWait bounds the delete of a session that did not get its first prompt.
const removeWait = 10 * time.Second

// ProviderFollowPlugin is the OpenCode server plugin that keeps every subagent on its parent session's provider
// (harness/opencode/plugin/provider-follow). A pane on a provider that runs its own models needs it: without it the
// owner's agents keep their own models, on another provider.
const ProviderFollowPlugin = "provider-follow"

// defaultPluginSettle is how long a loaded plugin list may still lack ProviderFollowPlugin.
const defaultPluginSettle = 2 * time.Second

// LaunchData is one pane: a new session that gets Prompt, or the existing Session.
type LaunchData struct {
	Agent   string
	Model   string
	Prompt  string
	Session string
	// Provider starts the pane on a provider of the table: its session model for a new session when Model is empty,
	// and its session and small model in the overlay; empty or openai keeps the owner's config.
	Provider string
}

// Server is a private OpenCode server that lives while its lease is open.
type Server struct {
	URL string
	// Lease is the write end of the server's stdin: the server ends when the last holder closes it.
	Lease *os.File
	// Stop ends the server.
	Stop func()
}

// Launcher starts the private server of a pane, makes its session ready, and then becomes the terminal of the
// session. The first prompt goes through the server's API once the server has loaded the agent, and the command
// of a `/name arguments` prompt: a terminal that sends it before that falls back to OpenCode's own default agent.
type Launcher struct {
	// Dir is the physical folder of the session.
	Dir string
	Env []string
	// StartServer starts a private server with env; it returns when the server listens.
	StartServer func(ctx context.Context, env []string) (Server, error)
	// Exec replaces this process with the terminal, which keeps the lease; it returns only on a failure.
	Exec   func(argv, env []string, lease *os.File) error
	Client *http.Client
	Poll   time.Duration
	// LoadWait bounds the wait for the server to load the agent and the command of the session.
	LoadWait time.Duration
	// PluginSettle is how long a loaded plugin list may still lack ProviderFollowPlugin; zero is 2 seconds.
	PluginSettle time.Duration
	// SignedIn fails when OpenCode on this machine has no sign-in for a provider.
	SignedIn func(ctx context.Context, provider string) error
	// Providers reads the per-role model table.
	Providers func() (Providers, error)
	// OnSession runs with the created or opened session id before Exec takes over.
	OnSession func(sessionID string)
}

// Launch runs the pane until the terminal takes over; it stops the server when it fails before that.
func (l Launcher) Launch(ctx context.Context, d LaunchData) error {
	if (d.Prompt == "") == (d.Session == "") {
		return errors.New("give either a prompt or a session")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("cannot make the server password: %w", err)
	}
	password := base64.RawURLEncoding.EncodeToString(key)
	inherited := l.Env
	follow := false
	if d.Provider != "" && d.Provider != ProviderOpenAI {
		var err error
		if inherited, follow, err = l.withProvider(ctx, &d); err != nil {
			return err
		}
	}
	// the terminal gets this environment through execve, which keeps duplicates: an inherited value must go
	var env []string
	for _, e := range inherited {
		if !strings.HasPrefix(e, "OPENCODE_PASSWORD=") && !strings.HasPrefix(e, fmt.Sprintf("%s=", PromptEnv)) {
			env = append(env, e)
		}
	}
	env = append(env, fmt.Sprintf("OPENCODE_PASSWORD=%s", password))
	if d.Prompt != "" {
		env = append(env, fmt.Sprintf("%s=%s", PromptEnv, d.Prompt))
	}
	server, err := l.StartServer(ctx, env)
	if err != nil {
		return fmt.Errorf("cannot start the private OpenCode server: %w", err)
	}
	api := client{http: l.Client, url: server.URL, password: password, dir: l.Dir} // pragma: allowlist secret
	if follow {
		if err := l.requireProviderFollow(ctx, api, d.Provider); err != nil {
			server.Stop()
			return err
		}
	}
	session, err := l.ready(ctx, api, d)
	if err != nil {
		server.Stop()
		return err
	}
	if l.OnSession != nil {
		l.OnSession(session)
	}
	argv := []string{"opencode", "--server", server.URL, "--auto", "--session", session}
	if err := l.Exec(argv, env, server.Lease); err != nil {
		server.Stop()
		return fmt.Errorf("cannot start the OpenCode terminal: %w", err)
	}
	return nil
}

// withProvider checks the sign-in of the provider where the pane runs, picks its main model for a new session, and
// returns the environment whose config overlay holds the provider's per-role models, and whether the pane needs
// ProviderFollowPlugin.
func (l Launcher) withProvider(ctx context.Context, d *LaunchData) ([]string, bool, error) {
	providers, err := l.Providers()
	if err != nil {
		return nil, false, err
	}
	models, err := providers.models(d.Provider)
	if err != nil {
		return nil, false, err
	}
	// unreachable today (ReadProviders lets only openai inherit, and Launch skips openai): a guard for the table
	if models.Inherit {
		return l.Env, false, nil
	}
	if err := l.SignedIn(ctx, d.Provider); err != nil {
		return nil, false, err
	}
	if d.Session == "" && d.Model == "" {
		d.Model = models.Model
	}
	const overlayKey = "OPENCODE_CONFIG_CONTENT="
	var base string
	env := make([]string, 0, len(l.Env)+1)
	for _, e := range l.Env {
		if value, ok := strings.CutPrefix(e, overlayKey); ok {
			base = value
			continue
		}
		env = append(env, e)
	}
	overlay, err := models.overlay(base, d.Model)
	if err != nil {
		return nil, false, err
	}
	return append(env, fmt.Sprintf("%s%s", overlayKey, overlay)), true, nil
}

// requireProviderFollow fails unless the private server lists ProviderFollowPlugin as active. A cold location lists
// no plugin at first and all of them a moment later: an empty list waits within LoadWait, and a loaded list without
// the plugin gets PluginSettle.
func (l Launcher) requireProviderFollow(ctx context.Context, api client, provider string) error {
	settle := l.PluginSettle
	if settle == 0 {
		settle = defaultPluginSettle
	}
	missing := fmt.Errorf("the OpenCode plugin %s is not loaded at %s, so the subagents of a %s pane would run on another provider: run harness/opencode/install.sh, then start again", ProviderFollowPlugin, l.Dir, provider)
	var settleBy time.Time
	err := l.wait(ctx, fmt.Sprintf("the plugin %s", ProviderFollowPlugin), func(ctx context.Context) (bool, error) {
		loaded, found, err := api.hasPlugin(ctx, ProviderFollowPlugin)
		switch {
		case err != nil || found:
			return found, err
		case !loaded:
			return false, nil
		case settleBy.IsZero():
			settleBy = time.Now().Add(settle)
		case time.Now().After(settleBy):
			return false, missing
		}
		return false, nil
	})
	if err != nil && ctx.Err() == nil && !settleBy.IsZero() {
		// LoadWait ended within the settle time: the list was loaded and still lacks the plugin
		return missing
	}
	return err
}

// ready returns the session that the terminal opens. A new session is made once the server has loaded its agent and
// the command of its prompt, and gets the prompt; an existing one opens at once, since its terminal sends no prompt.
func (l Launcher) ready(ctx context.Context, api client, d LaunchData) (string, error) {
	if d.Session != "" {
		return d.Session, nil
	}
	agent := d.Agent
	if agent == "" {
		var err error
		if agent, err = api.defaultAgent(ctx); err != nil {
			return "", err
		}
	}
	if err := l.wait(ctx, fmt.Sprintf("agent %s", agent), func(ctx context.Context) (bool, error) {
		return api.hasAgent(ctx, agent)
	}); err != nil {
		return "", err
	}
	first := parsePrompt(d.Prompt)
	if first.command != "" {
		if err := l.wait(ctx, fmt.Sprintf("command /%s", first.command), func(ctx context.Context) (bool, error) {
			return api.hasCommand(ctx, first.command)
		}); err != nil {
			return "", err
		}
	}
	session, err := api.create(ctx, agent, d.Model)
	if err != nil {
		return "", err
	}
	if err := api.send(ctx, session, first); err != nil {
		// a revive resumes the newest session of the run with no mission: a session without its first prompt must go
		if derr := api.remove(context.WithoutCancel(ctx), session); derr != nil {
			return "", errors.Join(err, derr)
		}
		return "", err
	}
	return session, nil
}

// wait polls found until it is true, within LoadWait.
func (l Launcher) wait(ctx context.Context, what string, found func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, l.LoadWait)
	defer cancel()
	for {
		ok, err := found(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			return err
		case ok:
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("the private OpenCode server did not load %s in %s", what, l.LoadWait)
			}
			return ctx.Err()
		case <-time.After(l.Poll):
		}
	}
}

// firstPrompt is the first prompt of a session: a named command with its arguments, or plain text.
type firstPrompt struct {
	command string
	text    string
}

// parsePrompt splits `/name arguments` as the OpenCode terminal does: the session prompt stores text as it is, so
// only the command route runs the template of a command.
func parsePrompt(prompt string) firstPrompt {
	rest, ok := strings.CutPrefix(prompt, "/")
	if !ok {
		return firstPrompt{text: prompt}
	}
	name, args := rest, ""
	if i := strings.IndexFunc(rest, unicode.IsSpace); i >= 0 {
		name, args = rest[:i], rest[i:]
	}
	if name == "" {
		return firstPrompt{text: prompt}
	}
	return firstPrompt{command: name, text: strings.TrimSpace(args)}
}

type client struct {
	http     *http.Client
	url      string
	password string
	dir      string
}

func (c client) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("cannot encode the body of %s %s: %w", method, path, err)
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("%s%s", c.url, path), payload)
	if err != nil {
		return 0, nil, fmt.Errorf("cannot make %s %s: %w", method, path, err)
	}
	req.SetBasicAuth("opencode", c.password)
	req.Header.Set("x-opencode-directory", c.dir)
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("cannot read the reply of %s %s: %w", method, path, err)
	}
	return resp.StatusCode, data, nil
}

// call decodes the data of a 200 reply into out.
func (c client) call(ctx context.Context, method, path string, body, out any) error {
	status, data, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("%s %s answered %d: %s", method, path, status, strings.TrimSpace(string(data)))
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("cannot read the reply of %s %s: %w", method, path, err)
	}
	return nil
}

// defaultAgent is the default_agent of the owner's config; a later config document overrides an earlier one.
func (c client) defaultAgent(ctx context.Context) (string, error) {
	var documents []struct {
		Info struct {
			DefaultAgent string `json:"default_agent"`
		} `json:"info"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/config", nil, &documents); err != nil {
		return "", err
	}
	agent := fallbackAgent
	for _, d := range documents {
		if d.Info.DefaultAgent != "" {
			agent = d.Info.DefaultAgent
		}
	}
	return agent, nil
}

// hasPlugin reports whether the server has listed its plugins yet, and whether id is among them and active.
func (c client) hasPlugin(ctx context.Context, id string) (loaded, found bool, err error) {
	var reply struct {
		Data []struct {
			ID    string `json:"id"`
			State struct {
				Status string `json:"status"`
			} `json:"state"`
		} `json:"data"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/plugin", nil, &reply); err != nil {
		return false, false, err
	}
	for _, p := range reply.Data {
		if p.ID == id && p.State.Status == "active" {
			return true, true, nil
		}
	}
	return len(reply.Data) > 0, false, nil
}

func (c client) hasAgent(ctx context.Context, agent string) (bool, error) {
	status, data, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/agent/%s", url.PathEscape(agent)), nil)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusNotFound:
		return false, nil
	case status != http.StatusOK:
		return false, fmt.Errorf("GET /api/agent/%s answered %d: %s", agent, status, strings.TrimSpace(string(data)))
	}
	var reply struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return false, fmt.Errorf("cannot read agent %s: %w", agent, err)
	}
	return reply.Data.ID == agent, nil
}

type Model struct {
	ProviderID string `json:"providerID"`
	ID         string `json:"id"`
	Variant    string `json:"variant,omitempty"`
}

// ParseModel reads provider/model#variant; the model id can hold a slash, the provider cannot.
func ParseModel(s string) (Model, error) {
	name, variant, _ := strings.Cut(s, "#")
	provider, id, ok := strings.Cut(name, "/")
	if !ok || provider == "" || id == "" {
		return Model{}, fmt.Errorf("model %q is not provider/model#variant", s)
	}
	return Model{ProviderID: provider, ID: id, Variant: variant}, nil
}

func (c client) create(ctx context.Context, agent, modelName string) (string, error) {
	type location struct {
		Directory string `json:"directory"`
	}
	body := struct {
		Agent    string   `json:"agent"`
		Model    *Model   `json:"model,omitempty"`
		Location location `json:"location"`
	}{Agent: agent, Location: location{Directory: c.dir}}
	if modelName != "" {
		m, err := ParseModel(modelName)
		if err != nil {
			return "", err
		}
		body.Model = &m
	}
	var reply struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/session", body, &reply); err != nil {
		return "", fmt.Errorf("cannot create the session: %w", err)
	}
	if reply.Data.ID == "" {
		return "", errors.New("cannot create the session: the reply has no session id")
	}
	return reply.Data.ID, nil
}

// hasCommand reports whether the server lists the command; a cold location lists its commands in parts.
func (c client) hasCommand(ctx context.Context, name string) (bool, error) {
	var reply struct {
		Data []struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/command", nil, &reply); err != nil {
		return false, err
	}
	for _, command := range reply.Data {
		if command.Name == name {
			return true, nil
		}
	}
	return false, nil
}

func (c client) send(ctx context.Context, session string, first firstPrompt) error {
	if first.command != "" {
		body := struct {
			Name string `json:"name"`
			Text string `json:"text"`
		}{Name: first.command, Text: first.text}
		path := fmt.Sprintf("/api/session/%s/command", url.PathEscape(session))
		status, data, err := c.do(ctx, http.MethodPost, path, body)
		switch {
		case err != nil:
			return fmt.Errorf("cannot run the first command: %w", err)
		case status != http.StatusNoContent && status != http.StatusOK:
			return fmt.Errorf("cannot run the first command: POST %s answered %d: %s", path, status, strings.TrimSpace(string(data)))
		}
		return nil
	}
	var reply struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body := struct {
		Text string `json:"text"`
	}{Text: first.text}
	if err := c.call(ctx, http.MethodPost, fmt.Sprintf("/api/session/%s/prompt", url.PathEscape(session)), body, &reply); err != nil {
		return fmt.Errorf("cannot send the first prompt: %w", err)
	}
	if reply.Data.ID == "" {
		return errors.New("cannot send the first prompt: the server stored no message")
	}
	return nil
}

func (c client) remove(ctx context.Context, session string) error {
	ctx, cancel := context.WithTimeout(ctx, removeWait)
	defer cancel()
	path := fmt.Sprintf("/api/session/%s", url.PathEscape(session))
	status, data, err := c.do(ctx, http.MethodDelete, path, nil)
	switch {
	case err != nil:
		return fmt.Errorf("cannot delete the session without its first prompt: %w", err)
	case status != http.StatusNoContent && status != http.StatusOK:
		return fmt.Errorf("cannot delete the session without its first prompt: DELETE %s answered %d: %s", path, status, strings.TrimSpace(string(data)))
	}
	return nil
}
