package usecase

import (
	"slices"
	"time"

	"github.com/sadensmol/autopilot/internal/domain"
)

const (
	// forecastSamples is how many of the latest runs count, and forecastMinimum how few are too few to trust.
	forecastSamples = 10
	forecastMinimum = 3
	// forecastDefault is the time of a whole run in a project with no history.
	forecastDefault = time.Hour
	forecastStep    = 5 * time.Minute
)

// forecastPhases are the phases of a run in order, each with the share of a whole run that is left at its start.
var forecastPhases = []struct {
	phase domain.Phase
	left  float64
}{
	{startPhaseKey, 1}, {"planning", 1}, {"implementing", 0.75}, {"qa", 0.5}, {"review", 0.35}, {prPhase, 0.2},
}

// forecast estimates the time until a run of a project is live, from the latest finished runs of the project.
type forecast struct {
	// left is, per phase, the time from the first start of the phase to the end of each finished run, the latest last.
	left map[domain.Phase][]time.Duration
	// starts are the first starts of the phases of each run that goes on.
	starts map[domain.IssueKey]map[domain.Phase]time.Time
	now    time.Time
}

// newForecast reads the phase moves of a project, the oldest first.
func newForecast(moves []domain.PhaseMove, now time.Time) forecast {
	f := forecast{left: map[domain.Phase][]time.Duration{}, starts: map[domain.IssueKey]map[domain.Phase]time.Time{}, now: now}
	for _, m := range moves {
		switch m.Phase {
		case donePhase:
			for phase, start := range f.starts[m.IssueKey] {
				f.left[phase] = append(f.left[phase], m.At.Sub(start))
			}
			delete(f.starts, m.IssueKey)
			continue
		case canceledPhase:
			delete(f.starts, m.IssueKey)
			continue
		case startPhaseKey:
			// a reopened issue starts again
			delete(f.starts, m.IssueKey)
		}
		if f.starts[m.IssueKey] == nil {
			f.starts[m.IssueKey] = map[domain.Phase]time.Time{}
		}
		if _, ok := f.starts[m.IssueKey][m.Phase]; !ok {
			f.starts[m.IssueKey][m.Phase] = m.At
		}
	}
	return f
}

// whole is the time of a run from its start.
func (f forecast) whole() time.Duration {
	return f.typical(0)
}

// remaining is the time until the run is live. A run that takes longer in a phase than usual still has the phases
// after it to do.
func (f forecast) remaining(run domain.Run) time.Duration {
	phase := run.Phase
	if phase == blockedPhase {
		phase = run.PreviousPhase
	}
	i := max(0, phaseIndex(phase))
	left := f.typical(i)
	if start, ok := f.starts[run.IssueKey][phase]; ok {
		left -= f.now.Sub(start)
	}
	atLeast := forecastStep
	if i+1 < len(forecastPhases) {
		atLeast = f.typical(i + 1)
	}
	return max(left, atLeast)
}

// typical is the time left at the start of the phase with index i: the median of the latest runs, or a share of a
// whole run while the project has too few of them.
func (f forecast) typical(i int) time.Duration {
	if median, ok := median(f.left[forecastPhases[i].phase]); ok {
		return median
	}
	whole, ok := median(f.left[startPhaseKey])
	if !ok {
		whole = forecastDefault
	}
	return time.Duration(float64(whole) * forecastPhases[i].left)
}

func phaseIndex(phase domain.Phase) int {
	for i, p := range forecastPhases {
		if p.phase == phase {
			return i
		}
	}
	return -1
}

func median(samples []time.Duration) (time.Duration, bool) {
	if len(samples) < forecastMinimum {
		return 0, false
	}
	latest := slices.Sorted(slices.Values(samples[max(0, len(samples)-forecastSamples):]))
	return (latest[(len(latest)-1)/2] + latest[len(latest)/2]) / 2, true
}

// roughly is a forecast for a person, rounded up to five minutes.
func roughly(d time.Duration) string {
	steps := max(1, (d+forecastStep-1)/forecastStep)
	return shortDuration(steps * forecastStep)
}
