package opencode

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/rs/zerolog/log"
	_ "modernc.org/sqlite"
)

const (
	// ChatGPTUsageURL is the plan usage API of ChatGPT, which the OpenAI login of OpenCode may read.
	ChatGPTUsageURL = "https://chatgpt.com/backend-api/wham/usage"
	usageTimeout    = 10 * time.Second
	exhaustedUsage  = 100
)

// OpenAIUsage reads the plan usage of the OpenAI login that OpenCode stores in its v2 credential table.
type OpenAIUsage struct {
	// DB is the path of opencode.db, which the reader opens read-only.
	DB       string
	Endpoint string
	Client   *http.Client
}

type openAILogin struct {
	access    string
	accountID string
}

type usageWindow struct {
	UsedPercent float64 `json:"used_percent"`
	ResetAt     int64   `json:"reset_at"`
}

// Reset estimates when the plan usage limit resets: the latest reset of the used-up windows, or the earliest reset
// of all windows when none reads as used up.
func (u OpenAIUsage) Reset(ctx context.Context) (time.Time, error) {
	login, err := u.login(ctx)
	if err != nil {
		return time.Time{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Endpoint, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("cannot build the ChatGPT usage request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", login.access))
	req.Header.Set("ChatGPT-Account-Id", login.accountID)
	resp, err := u.Client.Do(req)
	if err != nil {
		return time.Time{}, fmt.Errorf("cannot read the ChatGPT usage: %w", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msg("cannot close the ChatGPT usage response")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("cannot read the ChatGPT usage: status %d", resp.StatusCode)
	}
	var usage struct {
		RateLimit struct {
			Primary   *usageWindow `json:"primary_window"`
			Secondary *usageWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&usage); err != nil {
		return time.Time{}, fmt.Errorf("cannot parse the ChatGPT usage: %w", err)
	}
	var latestUsedUp, earliest int64
	for _, w := range []*usageWindow{usage.RateLimit.Primary, usage.RateLimit.Secondary} {
		if w == nil || w.ResetAt <= 0 {
			continue
		}
		if w.UsedPercent >= exhaustedUsage {
			latestUsedUp = max(latestUsedUp, w.ResetAt)
		}
		if earliest == 0 || w.ResetAt < earliest {
			earliest = w.ResetAt
		}
	}
	switch {
	case latestUsedUp > 0:
		return time.Unix(latestUsedUp, 0), nil
	case earliest > 0:
		return time.Unix(earliest, 0), nil
	}
	return time.Time{}, errors.New("the ChatGPT usage names no reset time")
}

func (u OpenAIUsage) login(ctx context.Context) (openAILogin, error) {
	dsn := url.URL{Scheme: "file", Path: u.DB, RawQuery: "mode=ro&_pragma=busy_timeout(1000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return openAILogin{}, fmt.Errorf("cannot open the OpenCode credential store: %w", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Warn().Ctx(ctx).Err(err).Msg("cannot close the OpenCode credential store")
		}
	}()
	var raw string
	err = db.QueryRowContext(ctx,
		"SELECT value FROM credential WHERE integration_id = ? ORDER BY active DESC, time_updated DESC LIMIT 1", ProviderOpenAI,
	).Scan(&raw)
	if err != nil {
		return openAILogin{}, fmt.Errorf("cannot read the OpenAI login of OpenCode: %w", err)
	}
	var value struct {
		Type     string `json:"type"`
		Access   string `json:"access"`
		Expires  int64  `json:"expires"`
		Metadata struct {
			AccountID string `json:"accountID"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return openAILogin{}, fmt.Errorf("cannot parse the OpenAI login of OpenCode: %w", err)
	}
	if value.Type != "oauth" || value.Access == "" {
		return openAILogin{}, errors.New("the OpenAI login of OpenCode is no ChatGPT sign-in")
	}
	if value.Expires > 0 && time.UnixMilli(value.Expires).Before(time.Now()) {
		return openAILogin{}, errors.New("the OpenAI login of OpenCode has expired")
	}
	return openAILogin{access: value.Access, accountID: value.Metadata.AccountID}, nil
}
