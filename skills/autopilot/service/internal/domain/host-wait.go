package domain

import "time"

// HostWait is a run's wait for a host request that the control room sent for it. EscalatedAt is zero until the
// stall watch told the control room that the request stays open too long.
type HostWait struct {
	IssueKey    IssueKey
	Request     string
	CreatedAt   time.Time
	EscalatedAt time.Time
}
