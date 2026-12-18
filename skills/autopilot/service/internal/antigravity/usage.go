package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	usageTimeout = 15 * time.Second
	FamilyGemini = "gemini"
	Family3P     = "3p"
)

var thirdPartyModel = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:3p|claude|opus|sonnet|haiku|gpt)(?:[^a-z0-9]|$)`)

type Bucket struct {
	ID                string
	Window            string
	RemainingFraction float64
	ResetAt           time.Time
}

type Quota struct {
	Buckets []Bucket
}

// QuotaFamily maps a model name or hint to its agy quota group prefix: "3p" for Claude/GPT models, else "gemini".
func QuotaFamily(model string) string {
	if thirdPartyModel.MatchString(model) {
		return Family3P
	}
	return FamilyGemini
}

// Available reports whether every bucket of family has remaining quota; when exhausted it returns the earliest
// non-zero reset time among exhausted buckets of that family.
func (q Quota) Available(family string) (bool, time.Time) {
	prefix := fmt.Sprintf("%s-", QuotaFamily(family))
	var resetAt time.Time
	exhausted := false
	for _, b := range q.Buckets {
		if !strings.HasPrefix(strings.ToLower(b.ID), prefix) {
			continue
		}
		if b.RemainingFraction > 0 {
			continue
		}
		exhausted = true
		if !b.ResetAt.IsZero() && (resetAt.IsZero() || b.ResetAt.Before(resetAt)) {
			resetAt = b.ResetAt
		}
	}
	if exhausted {
		return false, resetAt
	}
	return true, time.Time{}
}

// Usage runs `agy usage --json` and parses its quota buckets.
func Usage(ctx context.Context, bin string) (Quota, error) {
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	if bin == "" {
		bin = resolveBinary()
	}
	cmd := exec.CommandContext(ctx, bin, "usage", "--json")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return Quota{}, fmt.Errorf("cannot run agy usage: %s: %w", msg, err)
		}
		return Quota{}, fmt.Errorf("cannot run agy usage: %w", err)
	}
	return parseUsage(stdout.Bytes())
}

func resolveBinary() string {
	if path, err := exec.LookPath("agy"); err == nil {
		return path
	}
	if home, err := os.UserHomeDir(); err == nil {
		local := filepath.Join(home, ".local", "bin", "agy")
		if _, err := os.Stat(local); err == nil {
			return local
		}
	}
	return "agy"
}

func parseUsage(raw []byte) (Quota, error) {
	var reply struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID                string  `json:"id"`
						Window            string  `json:"window"`
						RemainingFraction float64 `json:"remaining_fraction"`
						ResetTime         string  `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return Quota{}, fmt.Errorf("cannot parse agy usage JSON: %w", err)
	}
	var buckets []Bucket
	for _, g := range reply.Command.Data.Groups {
		for _, b := range g.Buckets {
			var resetAt time.Time
			if b.ResetTime != "" {
				parsed, err := time.Parse(time.RFC3339Nano, b.ResetTime)
				if err != nil {
					return Quota{}, fmt.Errorf("cannot parse reset_time %q for bucket %s: %w", b.ResetTime, b.ID, err)
				}
				resetAt = parsed
			}
			buckets = append(buckets, Bucket{
				ID:                b.ID,
				Window:            b.Window,
				RemainingFraction: b.RemainingFraction,
				ResetAt:           resetAt,
			})
		}
	}
	if len(buckets) == 0 {
		return Quota{}, errors.New("agy usage returned no quota buckets")
	}
	return Quota{Buckets: buckets}, nil
}
