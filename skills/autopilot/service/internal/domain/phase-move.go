package domain

import "time"

// PhaseMove is the start of a phase of a run.
type PhaseMove struct {
	IssueKey IssueKey
	Phase    Phase
	At       time.Time
}
