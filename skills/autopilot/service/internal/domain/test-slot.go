package domain

import (
	"fmt"
	"time"
)

const TestLifetime = time.Hour

// TestSlot is the one test that may run on a device: the PR stack of a run's repo, or the default branch of a repo
// for an owner's test command, started from its checkout.
type TestSlot struct {
	// Workspace is the agterm workspace of the service that started the test.
	Workspace string
	// IssueKey is the run of a PR test; it is empty for the test of a default branch.
	IssueKey IssueKey
	Repo     string
	// ThreadTS is the thread of the test command of a default branch test.
	ThreadTS string `json:",omitempty"`
	// Dir is the checkout the stack runs from; Stop runs there.
	Dir  string
	Stop string
	At   time.Time
	AttemptID string `json:",omitempty"`
	// CardChannel and CardTS are the posted card of a default branch test, and SHA is the commit it runs, so a new
	// service can draw the card again with its own app address.
	CardChannel string `json:",omitempty"`
	CardTS      string `json:",omitempty"`
	SHA         string `json:",omitempty"`
	// Repeats are the cards that show a running default branch test again in other threads.
	Repeats []TestCardRef `json:",omitempty"`
}

// TestCardRef is a posted card of a default branch test.
type TestCardRef struct {
	ChannelID string
	ThreadTS  string
	TS        string
}

func (s TestSlot) ExpiresAt() time.Time {
	return s.At.Add(TestLifetime)
}

func (s TestSlot) Expired(now time.Time) bool {
	return s.At.IsZero() || s.At.After(now) || !now.Before(s.ExpiresAt())
}

// SameTest reports whether o is the same test as s: the same workspace, run or thread, and repo.
func (s TestSlot) SameTest(o TestSlot) bool {
	return s.Workspace == o.Workspace && s.IssueKey == o.IssueKey && s.ThreadTS == o.ThreadTS && s.Repo == o.Repo
}

// Of reports whether the slot holds the test of the repo of a run in the workspace.
func (s TestSlot) Of(workspace string, key IssueKey, repo string) bool {
	return s.Workspace == workspace && s.IssueKey == key && s.Repo == repo
}

// OfThread reports whether the slot holds the default branch test of the repo that a test command in the thread
// started in the workspace.
func (s TestSlot) OfThread(workspace, threadTS, repo string) bool {
	return s.Workspace == workspace && s.IssueKey == "" && s.ThreadTS == threadTS && s.Repo == repo
}

// Label names the test for a line of text: the repo of a run, or the repo on its default branch.
func (s TestSlot) Label() string {
	if s.IssueKey == "" {
		return fmt.Sprintf("%s on its default branch", s.Repo)
	}
	return fmt.Sprintf("%s of %s", s.Repo, s.IssueKey)
}
