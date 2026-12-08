package domain

import "time"

// Wait is an issue that waits for the issues that block it in Linear. The service starts its run when every blocker
// is done; ThreadTS is the thread that hears about it.
type Wait struct {
	IssueKey  IssueKey
	ChannelID string
	ThreadTS  string
	// After are the blockers the control room named; the blocked-by relations of the issue in Linear count too.
	After     []IssueKey
	CreatedAt time.Time
	EndedAt   time.Time
}
