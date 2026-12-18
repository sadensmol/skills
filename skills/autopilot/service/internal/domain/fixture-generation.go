package domain

import (
	"context"
	"maps"
	"reflect"
)

type admittedQAStep struct{}

func WithQAStep(ctx context.Context, key IssueKey) context.Context {
	return context.WithValue(ctx,admittedQAStep{},key)
}

func QAStepActive(ctx context.Context, key IssueKey) bool {
	current,ok:=ctx.Value(admittedQAStep{}).(IssueKey)
	return ok && current==key && key!="" && ctx.Err()==nil
}

func (r Run) FixtureCompletionMatches(current Run, admitted bool) bool {
	if r.Phase!="qa" || current.Phase!="qa" || !r.EndedAt.IsZero() || !current.EndedAt.IsZero() { return false }
	for _,run:=range []Run{r,current} {
		if len(run.PausedPIDs)!=0 || run.Pause!=PauseNone && !(admitted && run.Pause==PauseStep) { return false }
	}
	current.LastPostAt,current.UpdatedAt,current.Priority,current.IssueCreatedAt=r.LastPostAt,r.UpdatedAt,r.Priority,r.IssueCreatedAt
	current.Pause,current.PauseHit,current.PausedPIDs=r.Pause,r.PauseHit,r.PausedPIDs
	return reflect.DeepEqual(r,current)
}

type FixtureGeneration struct {
	Revision int
	ID string
	Stage string
	Before string
	Branch string
	RejectedBranch string
	Predecessor RedBase
	Rejection NativeAudit
	ArchiveHash string
	ArchiveHistory map[string]string
	Proof RedBase
	Gate Verdict
	Review NativeAudit
	Outcome string
}

func (f FixtureGeneration) Permits(next FixtureGeneration) bool {
	if next.ID == "" { return false }
	if f.ID == "" { return next.Stage == "reserved" }
	if f.ID != next.ID {
		history := maps.Clone(f.ArchiveHistory)
		if history == nil { history = map[string]string{} }
		history[f.ID] = f.ArchiveHash
		return f.Stage == "reviewed" && f.Outcome == "FAIL" && next.Stage == "reserved" && reflect.DeepEqual(next.Predecessor, f.Proof) && reflect.DeepEqual(next.ArchiveHistory, history)
	}
	unchanged := next
	unchanged.Revision, unchanged.Stage = f.Revision, f.Stage
	unchanged.Proof, unchanged.Gate, unchanged.Review, unchanged.Outcome = f.Proof, f.Gate, f.Review, f.Outcome
	if !reflect.DeepEqual(unchanged, f) { return false }
	switch f.Stage {
	case "reserved": return next.Stage == "prepared" && reflect.DeepEqual(next.Proof, f.Proof) && reflect.DeepEqual(next.Gate, f.Gate) && reflect.DeepEqual(next.Review, f.Review) && next.Outcome == f.Outcome
	case "prepared": return next.Stage == "accepted" && next.Proof.TestsSHA != "" && reflect.DeepEqual(next.Gate, f.Gate) && reflect.DeepEqual(next.Review, f.Review) && next.Outcome == f.Outcome
	case "accepted", "gated":
		if !reflect.DeepEqual(next.Proof, f.Proof) { return false }
		if next.Stage == "gated" { return next.Gate.SHA == f.Proof.TestsSHA && reflect.DeepEqual(next.Review, f.Review) && next.Outcome == f.Outcome }
		return f.Stage == "gated" && f.Gate.Passed() && next.Stage == "reviewed" && reflect.DeepEqual(next.Gate, f.Gate) && (next.Outcome == "PASS" || next.Outcome == "FAIL")
	}
	return false
}

func (r RedBase) FixtureCheckpoint() (FixtureCheckpoint, bool) {
	var result FixtureCheckpoint
	count := 0
	for _, claim := range r.CriteriaTests {
		if claim.Fixture != nil { result = *claim.Fixture; count++ }
	}
	return result, count == 1 && result.Receipt != ""
}
