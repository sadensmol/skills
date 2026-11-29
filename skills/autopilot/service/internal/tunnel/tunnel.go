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
	"time"

	"github.com/rs/zerolog/log"
)

var publicURL = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

// Open starts `cloudflared tunnel --url origin` and returns the public URL it prints. The tunnel runs until ctx
// ends. Open fails when cloudflared exits, or prints no URL within wait.
func Open(ctx context.Context, bin, origin string, wait time.Duration) (string, error) {
	cmd := exec.CommandContext(ctx, bin, "tunnel", "--no-autoupdate", "--url", origin)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("cannot read the output of cloudflared: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("cannot start cloudflared for %s: %w", origin, err)
	}
	found := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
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
		return url, nil
	case err := <-done:
		return "", err
	case <-timer.C:
		_ = cmd.Process.Kill()
		return "", fmt.Errorf("cloudflared for %s printed no URL in %s", origin, wait)
	case <-ctx.Done():
		return "", errors.Join(fmt.Errorf("the tunnel to %s was not opened", origin), ctx.Err())
	}
}
