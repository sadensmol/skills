package domain

import "time"

const (
	CardCloseFirstPause = time.Minute
	CardCloseMaxPause   = time.Hour
	CardCloseFailureCap = 8
)

// CardCloseRetry is the record of a Slack card whose close failed: how often, when it may be tried again, and when
// the service gave it up and told the control room.
type CardCloseRetry struct {
	ChannelID     string
	ThreadTS      string
	TS            string
	Failures      int
	NextAttemptAt time.Time
	AbandonedAt   time.Time
	ReportedAt    time.Time
}

// Held reports whether a close of the card must wait: it was given up, or its pause has not ended at now.
func (r CardCloseRetry) Held(now time.Time) bool {
	return r.Abandoned() || now.Before(r.NextAttemptAt)
}

func (r CardCloseRetry) Abandoned() bool {
	return !r.AbandonedAt.IsZero()
}

// Failed counts one more failed close at now and sets the next allowed try; the failure at the cap gives the card up.
func (r CardCloseRetry) Failed(now time.Time) CardCloseRetry {
	r.Failures++
	pause := CardCloseFirstPause
	for i := 1; i < r.Failures && pause < CardCloseMaxPause; i++ {
		pause *= 2
	}
	r.NextAttemptAt = now.Add(min(pause, CardCloseMaxPause))
	if r.Failures >= CardCloseFailureCap && r.AbandonedAt.IsZero() {
		r.AbandonedAt = now
	}
	return r
}
