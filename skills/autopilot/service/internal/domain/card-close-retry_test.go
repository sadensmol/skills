package domain_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/domain"
)

var cardCloseStart = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

func failedTimes(n int, at time.Time) domain.CardCloseRetry {
	r := domain.CardCloseRetry{ChannelID: "C1", ThreadTS: "1700000000.000001", TS: "1700000000.000002"}
	for range n {
		r = r.Failed(at)
	}
	return r
}

func TestCardCloseRetry_FailedPausesDoubleToAnHourAndGivesUpAtTheEighth(t *testing.T) {
	pauses := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute,
		32 * time.Minute, time.Hour}
	r := domain.CardCloseRetry{ChannelID: "C1", ThreadTS: "1700000000.000001", TS: "1700000000.000002"}
	now := cardCloseStart
	for i, pause := range pauses {
		t.Run(fmt.Sprintf("failure %d", i+1), func(t *testing.T) {
			r = r.Failed(now)
			require.Equal(t, i+1, r.Failures)
			require.Equal(t, now.Add(pause), r.NextAttemptAt)
			require.False(t, r.Abandoned())
			require.True(t, r.AbandonedAt.IsZero())
			now = r.NextAttemptAt
		})
	}
	t.Run("failure 8", func(t *testing.T) {
		r = r.Failed(now)
		require.Equal(t, 8, r.Failures)
		require.True(t, r.Abandoned())
		require.Equal(t, now, r.AbandonedAt)
		require.Equal(t, "C1", r.ChannelID)
		require.Equal(t, "1700000000.000002", r.TS)
	})
}

func TestCardCloseRetry_HeldInsideItsPauseAndAfterItIsGivenUp(t *testing.T) {
	cases := map[string]struct {
		record domain.CardCloseRetry
		at     time.Time
		want   bool
	}{
		"no failure yet":                  {record: failedTimes(0, cardCloseStart), at: cardCloseStart},
		"one second before the pause end": {record: failedTimes(1, cardCloseStart), at: cardCloseStart.Add(59 * time.Second), want: true},
		"at the pause end":                {record: failedTimes(1, cardCloseStart), at: cardCloseStart.Add(time.Minute)},
		"after the pause end":             {record: failedTimes(1, cardCloseStart), at: cardCloseStart.Add(5 * time.Minute)},
		"third failure after two minutes": {record: failedTimes(3, cardCloseStart), at: cardCloseStart.Add(2 * time.Minute), want: true},
		"seventh failure after an hour":   {record: failedTimes(7, cardCloseStart), at: cardCloseStart.Add(time.Hour)},
		"given up, long after its pause":  {record: failedTimes(8, cardCloseStart), at: cardCloseStart.Add(100 * time.Hour), want: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.want, c.record.Held(c.at))
		})
	}
}
