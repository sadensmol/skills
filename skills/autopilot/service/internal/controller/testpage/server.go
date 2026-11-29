// Package controllertestpage serves the page that a Test button of a PR card opens: it shows how far the test of
// the PR got, and opens the app once it answers.
package controllertestpage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/sadensmol/autopilot/internal/domain"
	"github.com/sadensmol/autopilot/internal/usecase"
)

const shutdownTimeout = 5 * time.Second

// IStates reads the test state of a run's repo.
type IStates interface {
	State(key domain.IssueKey, repo string) (usecase.TestState, bool)
}

type stateBody struct {
	Phase  string `json:"phase"`
	Detail string `json:"detail"`
	URL    string `json:"url,omitempty"`
}

// Handler routes GET /test/{key}/{repo} to the page and GET /test/{key}/{repo}/state to its state.
func Handler(states IStates) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /test/{key}/{repo}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		page := struct{ Key, Repo string }{Key: r.PathValue("key"), Repo: r.PathValue("repo")}
		if err := pageTemplate.Execute(w, page); err != nil {
			log.Warn().Ctx(r.Context()).Err(err).Msgf("cannot write the test page of %s", page.Key)
		}
	})
	mux.HandleFunc("GET /test/{key}/{repo}/state", func(w http.ResponseWriter, r *http.Request) {
		body := stateBody{Phase: "waiting", Detail: "waiting for the click to reach the service"}
		if s, ok := states.State(domain.IssueKey(r.PathValue("key")), r.PathValue("repo")); ok {
			body = stateBody{Phase: string(s.Phase), Detail: s.Detail, URL: s.URL}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(body); err != nil {
			log.Warn().Ctx(r.Context()).Err(err).Msg("cannot write a test state")
		}
	})
	return mux
}

// Serve serves h on addr until ctx ends.
func Serve(ctx context.Context, addr string, h http.Handler) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("cannot listen on %s for the test page: %w", addr, err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return fmt.Errorf("test page server stopped: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("cannot stop the test page server: %w", err)
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("test page server stopped: %w", err)
	}
	return nil
}

var pageTemplate = template.Must(template.New("test").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Test {{.Key}}</title>
<style>
:root { color-scheme: light dark; }
body { font: 16px/1.5 system-ui, sans-serif; max-width: 40rem; margin: 15vh auto; padding: 0 16px; }
.detail { opacity: .7; }
.failed { color: #c62828; }
</style>
</head>
<body>
<h1>Test {{.Key}} · {{.Repo}}</h1>
<p id="phase">Starting…</p>
<p id="detail" class="detail"></p>
<script>
const stateURL = location.pathname.replace(/\/$/, "") + "/state";
// the click reaches the service while this page loads: a ready or failed state from an earlier test counts only
// once this test was seen starting, or after a grace time
const loaded = Date.now();
let seenStart = false;
async function poll() {
  try {
    const s = await (await fetch(stateURL, {cache: "no-store"})).json();
    document.getElementById("detail").textContent = s.detail;
    const phase = document.getElementById("phase");
    if (s.phase === "starting") seenStart = true;
    const settled = seenStart || Date.now() - loaded > 10000;
    if (settled && s.phase === "ready") { phase.textContent = "Ready. Opening the app…"; location.replace(s.url); return; }
    if (settled && s.phase === "failed") { phase.textContent = "The test failed."; phase.className = "failed"; return; }
    if (settled && s.phase === "busy") { phase.textContent = "Another test runs on this device."; phase.className = "failed"; return; }
    if (settled && s.phase === "stopped") { phase.textContent = "The test was stopped."; return; }
    phase.textContent = "Starting…";
  } catch (e) {
    document.getElementById("detail").textContent = "cannot reach the service; trying again";
  }
  setTimeout(poll, 2000);
}
poll();
</script>
</body>
</html>
`))
