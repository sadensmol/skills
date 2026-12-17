package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/opencode"
)

const (
	openCodeRequestTimeout = 30 * time.Second
	openCodeLoadPoll       = 200 * time.Millisecond
	openCodeLoadWait       = 2 * time.Minute
)

const (
	providerFile       = "provider"
	modelFile          = "model"
	controlSessionFile = "control-session"
	// googleHarnessFile pins the harness of the runs on the Google provider: `opencode` keeps them in OpenCode. A
	// missing file, or `antigravity`, runs them in agy.
	googleHarnessFile = "google-harness"
)

var openCodeDBPath = defaultOpenCodeDBPath

func defaultOpenCodeDBPath() (string, error) {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot find the OpenCode data folder: %w", err)
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "opencode", "opencode.db"), nil
}

// controlSessionModel reads the live provider and model of the control room's OpenCode session from opencode.db when
// control-session names one; ok is false when no live session model is available.
func controlSessionModel(settingsDir string) (provider, model string, ok bool, err error) {
	rawID, err := os.ReadFile(filepath.Join(settingsDir, controlSessionFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("cannot read %s: %w", filepath.Join(settingsDir, controlSessionFile), err)
	}
	sessionID := strings.TrimSpace(string(rawID))
	if sessionID == "" {
		return "", "", false, nil
	}
	dbPath, err := openCodeDBPath()
	if err != nil {
		return "", "", false, nil
	}
	if _, err := os.Stat(dbPath); err != nil {
		return "", "", false, nil
	}
	u := url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro&_pragma=busy_timeout(1000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return "", "", false, nil
	}
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("cannot close the OpenCode session store: %w", cerr)
		}
	}()
	var rawModel string
	qerr := db.QueryRow(`SELECT coalesce(model, '') FROM session_v2 WHERE id = ?`, sessionID).Scan(&rawModel)
	if errors.Is(qerr, sql.ErrNoRows) || strings.TrimSpace(rawModel) == "" {
		return "", "", false, nil
	}
	if qerr != nil {
		return "", "", false, nil
	}
	var m opencode.Model
	if uerr := json.Unmarshal([]byte(rawModel), &m); uerr != nil || m.ProviderID == "" || m.ID == "" {
		return "", "", false, nil
	}
	formatted := fmt.Sprintf("%s/%s", m.ProviderID, m.ID)
	if m.Variant != "" && m.Variant != "default" {
		formatted = fmt.Sprintf("%s#%s", formatted, m.Variant)
	}
	return m.ProviderID, formatted, true, nil
}

// controlProvider is the OpenCode provider of the control room; empty when the control room has no record, which is
// the owner's config. An empty record is a failed detection: it fails, and never reads as the owner's config.
func controlProvider(settingsDir string) (string, error) {
	provider, _, ok, err := controlSessionModel(settingsDir)
	if err != nil {
		return "", err
	}
	if !ok {
		path := filepath.Join(settingsDir, providerFile)
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("cannot read %s: %w", path, err)
		}
		provider = strings.TrimSpace(string(data))
		if provider == "" {
			return "", fmt.Errorf("the provider record %s is empty: start the control room from OpenCode again", path)
		}
	}
	if provider == opencode.ProviderOpenAI {
		return provider, nil
	}
	providers, err := opencode.LoadProviders()
	if err != nil {
		return "", err
	}
	if err := providers.Check(provider); err != nil {
		return "", fmt.Errorf("%s: %w", filepath.Join(settingsDir, providerFile), err)
	}
	return provider, nil
}

// googleHarness is the harness of the runs on the Google provider: antigravity, unless the settings pin opencode.
func googleHarness(settingsDir string) (string, error) {
	path := filepath.Join(settingsDir, googleHarnessFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return domain.HarnessAntigravity, nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %w", path, err)
	}
	switch harness := strings.TrimSpace(string(data)); harness {
	case domain.HarnessAntigravity, domain.HarnessOpenCode:
		return harness, nil
	default:
		return "", fmt.Errorf("%s holds %q: write %s or %s", path, harness, domain.HarnessAntigravity, domain.HarnessOpenCode)
	}
}

// controlModel is the OpenCode model (provider/model#variant) of the control room; empty when none is recorded.
func controlModel(settingsDir string) (string, error) {
	_, model, ok, err := controlSessionModel(settingsDir)
	if err != nil {
		return "", err
	}
	if ok {
		return model, nil
	}
	path := filepath.Join(settingsDir, modelFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %w", path, err)
	}
	model = strings.TrimSpace(string(data))
	if model == "" {
		return "", fmt.Errorf("the model record %s is empty: start the control room from OpenCode again", path)
	}
	if _, err := opencode.ParseModel(model); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return model, nil
}

func writeAtomicFile(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), fmt.Sprintf("%s.*", filepath.Base(path)))
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	tmpName := tmp.Name()
	if _, err := fmt.Fprintf(tmp, "%s\n", content); err != nil {
		if cerr := tmp.Close(); cerr != nil {
			return fmt.Errorf("cannot write %s: %w", path, err)
		}
		if rerr := os.Remove(tmpName); rerr != nil {
			return fmt.Errorf("cannot write %s: %w", path, err)
		}
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	return nil
}

// openCodeLauncher is the launcher of `autopilot opencode`; tests replace its server and its terminal.
var openCodeLauncher = func(dir string) opencode.Launcher {
	return opencode.Launcher{
		Dir:         dir,
		Env:         os.Environ(),
		StartServer: opencode.StartServer,
		Exec:        opencode.Exec,
		Client:      &http.Client{Timeout: openCodeRequestTimeout},
		Poll:        openCodeLoadPoll,
		LoadWait:    openCodeLoadWait,
		SignedIn:    opencode.SignedIn,
		Providers:   opencode.LoadProviders,
	}
}

// openCode runs an unattended OpenCode pane in the current folder: a private server with the environment of the
// pane, a new session that gets --prompt (or the existing --session), then the terminal of that session.
func openCode(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("opencode", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var d opencode.LaunchData
	fs.StringVar(&d.Agent, "agent", "", "agent of a new session (default: the default agent of the OpenCode config)")
	fs.StringVar(&d.Model, "model", "", "model of a new session, provider/model#variant (default: the model of the agent)")
	fs.StringVar(&d.Prompt, "prompt", "", "first prompt of a new session")
	fs.StringVar(&d.Session, "session", "", "existing session to open")
	fs.StringVar(&d.Provider, "provider", "", "provider whose per-role models the session uses (default: the OpenCode config)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 || (d.Prompt == "") == (d.Session == "") {
		fmt.Fprintln(stderr, "usage: autopilot opencode [--provider P] [--agent A] [--model provider/model#variant] --prompt TEXT | --session ID")
		return exitUsage
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "autopilot opencode: cannot read the current folder: %v\n", err)
		return exitError
	}
	// OpenCode keys a location by its physical path: a symlinked one opens cold and loses the agents
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		fmt.Fprintf(stderr, "autopilot opencode: cannot resolve %s: %v\n", cwd, err)
		return exitError
	}
	launcher := openCodeLauncher(dir)
	if d.Prompt == "/autopilot" && launcher.OnSession == nil {
		settingsDir := filepath.Join(dir, ".workspace", "autopilot")
		if info, statErr := os.Stat(settingsDir); statErr == nil && info.IsDir() {
			launcher.OnSession = func(sessionID string) {
				if werr := writeAtomicFile(filepath.Join(settingsDir, controlSessionFile), sessionID); werr != nil {
					fmt.Fprintf(stderr, "autopilot opencode: %v\n", werr)
				}
			}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := launcher.Launch(ctx, d); err != nil {
		fmt.Fprintf(stderr, "autopilot opencode: %v\n", err)
		return exitError
	}
	return exitOK
}
