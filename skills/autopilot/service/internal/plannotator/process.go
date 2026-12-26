package plannotator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type StartData struct {
	Bin string
	Dir string
	Documents []string
	Port int
	URL string
	Title string
}

type Session struct {
	cmd *exec.Cmd
	done chan struct{}
	err error
	client *http.Client
	origin string
	dir string
}

func Start(ctx context.Context, d StartData) (*Session, error) {
	version, err := exec.CommandContext(ctx, d.Bin, "--version").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot read the Plannotator version (%s): %w", d.Bin, err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(version)), "plannotator ") {
		return nil, fmt.Errorf("cannot recognize the Plannotator version (%s)", d.Bin)
	}
	if err := os.WriteFile(filepath.Join(d.Dir, "version.txt"), version, 0o600); err != nil {
		return nil, fmt.Errorf("cannot save the Plannotator version: %w", err)
	}
	args := append([]string{"annotate"}, d.Documents...)
	args = append(args, "--gate", "--json", "--require-approval", "--result-file", filepath.Join(d.Dir, "result.json"), "--title", d.Title)
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	cmd.Dir = filepath.Join(d.Dir, "documents")
	public, err := url.Parse(d.URL)
	if err != nil || public.Scheme != "https" || public.Host == "" {
		return nil, fmt.Errorf("document review needs an HTTPS tunnel URL")
	}
	cmd.Env = append(os.Environ(), "PLANNOTATOR_REMOTE=0", fmt.Sprintf("PLANNOTATOR_PORT=%d", d.Port),
		"PLANNOTATOR_BROWSER=none", "PLANNOTATOR_AI=disabled", "PLANNOTATOR_SHARE=disabled", "PLANNOTATOR_UPDATE_CHECK=0",
		fmt.Sprintf("PLANNOTATOR_DATA_DIR=%s", filepath.Join(d.Dir, "plannotator-data")),
		fmt.Sprintf("PLANNOTATOR_ALLOWED_HOSTS=%s", public.Hostname()))
	log, err := os.OpenFile(filepath.Join(d.Dir, "process.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open the document review log: %w", err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		log.Close()
		return nil, fmt.Errorf("cannot start Plannotator: %w", err)
	}
	s := &Session{cmd: cmd, done: make(chan struct{}), client: &http.Client{Timeout: 2 * time.Second}, origin: fmt.Sprintf("http://127.0.0.1:%s", strconv.Itoa(d.Port)), dir: d.Dir}
	go func() {
		s.err = cmd.Wait()
		log.Close()
		close(s.done)
	}()
	readyCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		body, status, err := s.get(readyCtx, "/api/plan")
		if err == nil && status == http.StatusOK {
			var plan struct { Gate bool `json:"gate"` }
			if json.Unmarshal(body, &plan) == nil && plan.Gate {
				matches := true
				for _, doc := range d.Documents {
					quoted, _ := json.Marshal(doc)
					matches = matches && strings.Contains(string(body), string(quoted))
				}
				if matches {
					return s, nil
				}
			}
		}
		select {
		case <-s.done:
			// a page that a person decided before this poll saw it ready still ends with its result
			if _, err := os.Stat(filepath.Join(d.Dir, "result.json")); err == nil {
				return s, nil
			}
			return nil, fmt.Errorf("Plannotator ended before its review opened; see %s", filepath.Join(d.Dir, "process.log"))
		case <-readyCtx.Done():
			syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			<-s.done
			return nil, fmt.Errorf("cannot confirm the local Plannotator document session: %w", readyCtx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s *Session) get(ctx context.Context, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s%s", s.origin, path), nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	var body json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		if errors.Is(err, io.EOF) {
			// plannotator answers 204 with no body when nothing is saved
			return nil, resp.StatusCode, nil
		}
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

func (s *Session) SaveDraft(ctx context.Context) error {
	body, status, err := s.get(ctx, "/api/draft")
	if err != nil {
		select {
		case <-s.done:
			return nil
		default:
			return fmt.Errorf("cannot preserve the document review draft: %w", err)
		}
	}
	if status != http.StatusOK || len(body) == 0 {
		return nil
	}
	if err := os.WriteFile(filepath.Join(s.dir, "draft.json"), body, 0o600); err != nil {
		return fmt.Errorf("cannot save document review draft: %w", err)
	}
	return nil
}

func (s *Session) VerifyAssets(ctx context.Context, paths []string) error {
	for _, path := range paths {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/image?path=%s", s.origin, url.QueryEscape(path)), nil)
		if err != nil { return fmt.Errorf("cannot request review image: %w", err) }
		response, err := s.client.Do(req)
		if err != nil { return fmt.Errorf("cannot verify review image: %w", err) }
		response.Body.Close()
		if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "image/") { return fmt.Errorf("review image does not render (HTTP %d): %s", response.StatusCode, path) }
	}
	return nil
}

func (s *Session) Wait() error {
	<-s.done
	return s.err
}
