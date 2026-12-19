package opencode_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/sadensmol/autopilot/internal/opencode"
)

const (
	usageAccess  = "access-token"
	usageAccount = "account-1"
	earlyReset   = 1900000000
	lateReset    = 1900600000
)

func credentialStore(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	value := fmt.Sprintf(`{"type":"oauth","access":%q,"expires":%d,"metadata":{"accountID":%q}}`, usageAccess, time.Now().Add(time.Hour).UnixMilli(), usageAccount)
	_, err = db.Exec(`CREATE TABLE credential (id TEXT, integration_id TEXT, value TEXT, active INTEGER, time_updated INTEGER);
		INSERT INTO credential VALUES ('c1', 'openai', ?, 1, 1)`, value)
	require.NoError(t, err)
	return path
}

// fails when the estimated reset of the ChatGPT usage limit picks the wrong window.
func TestOpenAIUsageReset_EstimatesFromTheUsedUpWindows(t *testing.T) {
	cases := map[string]struct {
		windows string
		want    int64
	}{
		"both windows used up":            {windows: fmt.Sprintf(`"primary_window":{"used_percent":100,"reset_at":%d},"secondary_window":{"used_percent":100,"reset_at":%d}`, earlyReset, lateReset), want: lateReset},
		"only the later window used up":   {windows: fmt.Sprintf(`"primary_window":{"used_percent":40,"reset_at":%d},"secondary_window":{"used_percent":100,"reset_at":%d}`, earlyReset, lateReset), want: lateReset},
		"only the earlier window used up": {windows: fmt.Sprintf(`"primary_window":{"used_percent":100,"reset_at":%d},"secondary_window":{"used_percent":20,"reset_at":%d}`, earlyReset, lateReset), want: earlyReset},
		"no window reads used up":         {windows: fmt.Sprintf(`"primary_window":{"used_percent":99,"reset_at":%d},"secondary_window":{"used_percent":10,"reset_at":%d}`, lateReset, earlyReset), want: earlyReset},
	}
	db := credentialStore(t)
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != fmt.Sprintf("Bearer %s", usageAccess) || r.Header.Get("ChatGPT-Account-Id") != usageAccount {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, err := fmt.Fprintf(w, `{"rate_limit":{%s}}`, c.windows)
				require.NoError(t, err)
			}))
			defer server.Close()

			got, err := opencode.OpenAIUsage{DB: db, Endpoint: server.URL, Client: server.Client()}.Reset(t.Context())

			require.NoError(t, err)
			require.Equal(t, time.Unix(c.want, 0), got)
		})
	}
}
