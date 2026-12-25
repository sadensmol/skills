// Package tunnel opens cloudflared quick tunnels, so a browser outside the device's network reaches a local port.
package tunnel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

var publicURL = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

// Tunnel is an open quick tunnel: Ended is closed when cloudflared exits.
type Tunnel struct {
	URL   string
	Ended <-chan struct{}
}

// Open starts `cloudflared tunnel --url origin` and returns the public URL it prints. The tunnel runs until ctx
// ends. Open fails when cloudflared exits, or prints no URL within wait.
func Open(ctx context.Context, bin, origin string, wait time.Duration) (Tunnel, error) {
	cmd := exec.CommandContext(ctx, bin, "tunnel", "--no-autoupdate", "--url", origin)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return Tunnel{}, fmt.Errorf("cannot read the output of cloudflared: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return Tunnel{}, fmt.Errorf("cannot start cloudflared for %s: %w", origin, err)
	}
	found := make(chan string, 1)
	done := make(chan error, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		var tail []string
		scanner := bufio.NewScanner(stderr)
		sent := false
		for scanner.Scan() {
			line := scanner.Text()
			if !sent {
				if url := publicURL.FindString(line); url != "" {
					found <- url
					sent = true
					continue
				}
				tail = append(tail, line)
				if len(tail) > 5 {
					tail = tail[1:]
				}
			}
		}
		err := cmd.Wait()
		if sent {
			log.Warn().Err(err).Msgf("the tunnel to %s ended", origin)
			return
		}
		done <- fmt.Errorf("cloudflared for %s exited without a URL (%v): %s", origin, err, strings.Join(tail, " | "))
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case url := <-found:
		return Tunnel{URL: url, Ended: ended}, nil
	case err := <-done:
		return Tunnel{}, err
	case <-timer.C:
		_ = cmd.Process.Kill()
		return Tunnel{}, fmt.Errorf("cloudflared for %s printed no URL in %s", origin, wait)
	case <-ctx.Done():
		return Tunnel{}, errors.Join(fmt.Errorf("the tunnel to %s was not opened", origin), ctx.Err())
	}
}

// URLs holds the public URL of each tunnel that is open; Keep fills it in the background.
type URLs struct {
	mu   sync.RWMutex
	urls map[string]string
	// opened has a channel per tunnel that Keep opens, closed once the tunnel is open.
	opened map[string]chan struct{}
}

func NewURLs() *URLs {
	return &URLs{urls: map[string]string{}, opened: map[string]chan struct{}{}}
}

// Get is the public URL of the tunnel name, when it is open.
func (u *URLs) Get(name string) (string, bool) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	url, ok := u.urls[name]
	return url, ok
}

// Await waits until the tunnel name is open or ctx ends; a tunnel that Keep does not open needs no wait.
func (u *URLs) Await(ctx context.Context, name string) {
	u.mu.RLock()
	opened := u.opened[name]
	u.mu.RUnlock()
	if opened == nil {
		return
	}
	select {
	case <-opened:
	case <-ctx.Done():
	}
}

// Spec is one tunnel that Keep opens: Path is added to its public URL; Retry is the first wait after a failure,
// which doubles up to MaxRetry.
type Spec struct {
	Bin, Name, Origin, Path string
	Wait, Retry, MaxRetry   time.Duration
}

// Keep opens the tunnel of spec in the background, again after each failure, such as the rate limit of quick
// tunnels when several open at once, until it opens or ctx ends.
func (u *URLs) Keep(ctx context.Context, spec Spec) {
	opened := make(chan struct{})
	u.mu.Lock()
	u.opened[spec.Name] = opened
	u.mu.Unlock()
	go func() {
		delay := spec.Retry
		for {
			quick, err := Open(ctx, spec.Bin, spec.Origin, spec.Wait)
			if err == nil {
				url := fmt.Sprintf("%s%s", quick.URL, spec.Path)
				u.mu.Lock()
				u.urls[spec.Name] = url
				u.mu.Unlock()
				close(opened)
				log.Info().Msgf("tunnel of %s: %s", spec.Name, url)
				return
			}
			if ctx.Err() != nil {
				return
			}
			log.Warn().Err(err).Msgf("cannot open the tunnel of %s: it tries again in %s", spec.Name, delay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(delay*2, spec.MaxRetry)
		}
	}()
}
