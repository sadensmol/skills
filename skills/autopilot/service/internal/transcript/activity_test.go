package transcript_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/transcript"
	"github.com/sadensmol/autopilot/tests"
)

func activityStore(t *testing.T) (*sql.DB, transcript.Activity) {
	t.Helper()
	path := tests.NewOpenCodeV2Store(t)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db, transcript.Activity{OpenCodeDB: path}
}

type activityToolData struct {
	session string
	id      string
	updated int64
	tool    tests.OpenCodeV2ToolData
}

// addActivityTool stores a tool call as the only part of its own message.
func addActivityTool(t *testing.T, db *sql.DB, d activityToolData) {
	t.Helper()
	d.tool.ID = d.id
	tests.AddOpenCodeV2Part(t, db, tests.OpenCodeV2Part{Message: fmt.Sprintf("message-%s", d.id), Session: d.session, Created: d.updated, Data: tests.OpenCodeV2Tool(d.tool)})
}

func shellCall(status, command string) tests.OpenCodeV2ToolData {
	return tests.OpenCodeV2ToolData{Name: "shell", Status: status, Input: map[string]any{"command": command}}
}

func TestActivity_OpenCodeDoesNotReadOtherRunsPayloads(t *testing.T) {
	t.Parallel()
	db, activity := activityStore(t)
	base := t.TempDir()
	tests.AddOpenCodeV2Session(t, db, tests.OpenCodeV2Session{ID: "coordinator", Directory: base, Created: 1})
	tests.AddOpenCodeV2Session(t, db, tests.OpenCodeV2Session{ID: "builder", Parent: "coordinator", Directory: base, Created: 2})
	tests.AddOpenCodeV2Session(t, db, tests.OpenCodeV2Session{ID: "other", Directory: "/other-run", Created: 3})
	_, err := db.Exec(`insert into session_part values ('outside', 'other', 0, 'tool', 'outside', 9000, 9000, 'unrelated incomplete native payload')`)
	require.NoError(t, err)
	addActivityTool(t, db, activityToolData{session: "builder", id: "work", updated: 2000, tool: shellCall("running", "make test")})

	progress, err := activity.Progress(t.Context(), base, "")

	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(2000), progress.At)
	require.True(t, progress.Busy)
}

func TestActivity_OpenCodeRestoredWorkersRequireNativeRunLineage(t *testing.T) {
	for _, change := range []string{
		"verified continuation", "running continuation", "archived original", "physical run path", "QA continuation", "reviewer continuation",
		"unbound report id", "missing original", "duplicate original", "original belongs elsewhere",
		"original parent mismatch", "original role mismatch", "original is continuation", "original overlaps continuation", "failed original",
		"continuation parent mismatch", "continuation child mismatch", "continuation role mismatch",
		"failed continuation", "missing continuation timing", "child belongs elsewhere", "origin belongs elsewhere",
	} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			db, activity := activityStore(t)
			base := physicalTempDir(t)
			for _, session := range []tests.OpenCodeV2Session{
				{ID: "original", Directory: base, Agent: "main", Created: 1},
				{ID: "worker", Parent: "original", Directory: base, Agent: "autopilot-builder", Created: 2},
				{ID: "sibling", Parent: "original", Directory: base, Agent: "autopilot-qa", Created: 3},
				{ID: "coordinator", Directory: base, Agent: "main", Created: 10},
				{ID: "other", Directory: "/other-run", Agent: "main", Created: 11},
			} {
				tests.AddOpenCodeV2Session(t, db, session)
			}
			for _, call := range []activityToolData{
				{session: "coordinator", id: "current", updated: 1000, tool: shellCall("completed", "go test ./...")},
				{session: "original", id: "old", updated: 9000, tool: shellCall("running", "make test")},
				{session: "sibling", id: "sibling-work", updated: 10000, tool: shellCall("running", "make test")},
				{session: "worker", id: "worker-work", updated: 2000, tool: shellCall("running", "make test")},
				{session: "original", id: "launch", updated: 4, tool: tests.OpenCodeV2ToolData{Name: "subagent", Status: "completed", Input: map[string]any{"agent": "autopilot-builder", "description": "build", "prompt": "build"}, Metadata: map[string]any{"sessionID": "worker", "status": "running"}, Created: 2, Completed: 4}},
				{session: "coordinator", id: "resume", updated: 12, tool: tests.OpenCodeV2ToolData{Name: "subagent", Status: "completed", Input: map[string]any{"agent": "autopilot-builder", "sessionID": "worker", "description": "build", "prompt": "continue"}, Metadata: map[string]any{"sessionID": "worker", "status": "running"}, Created: 11, Completed: 12}},
			} {
				addActivityTool(t, db, call)
			}
			query := ""
			switch change {
			case "running continuation":
				query = `update session_part set data=json_set(data,'$.state.status','running') where call_id='resume'`
			case "archived original":
				query = `update session_v2 set time_archived=9 where id='original'`
			case "QA continuation":
				query = `update session_part set data=json_set(data,'$.state.input.agent','autopilot-qa') where call_id in ('launch','resume'); update session_v2 set agent='autopilot-qa' where id='worker'`
			case "reviewer continuation":
				query = `update session_part set data=json_set(data,'$.state.input.agent','autopilot-reviewer') where call_id in ('launch','resume'); update session_v2 set agent='autopilot-reviewer' where id='worker'`
			case "physical run path":
				link := filepath.Join(t.TempDir(), "run-link")
				require.NoError(t, os.Symlink(base, link))
				base = link
			case "unbound report id":
				query = `update session_part set data=json_set(data,'$.name','write','$.state.input',json_object('path','run/builder-1.md','content','worker')) where call_id='resume'`
			case "missing original":
				query = `delete from session_part where call_id='launch'`
			case "duplicate original":
				query = `insert into session_part select 'message-duplicate',session_id,ordinal,type,'duplicate',time_created,time_updated,data from session_part where call_id='launch'`
			case "original belongs elsewhere":
				query = `update session_part set session_id='other' where call_id='launch'`
			case "original parent mismatch":
				query = `update session_v2 set parent_id='sibling' where id='worker'`
			case "original role mismatch":
				query = `update session_part set data=json_set(data,'$.state.input.agent','autopilot-qa') where call_id='launch'`
			case "original is continuation":
				query = `update session_part set data=json_set(data,'$.state.input.sessionID','worker') where call_id='launch'`
			case "original overlaps continuation":
				query = `update session_part set data=json_set(data,'$.time.completed',15) where call_id='launch'`
			case "failed original":
				query = `update session_part set data=json_set(data,'$.state.status','error') where call_id='launch'`
			case "continuation parent mismatch":
				query = `update session_part set session_id='other' where call_id='resume'`
			case "continuation child mismatch":
				query = `update session_part set data=json_set(data,'$.state.metadata.sessionID','sibling') where call_id='resume'`
			case "continuation role mismatch":
				query = `update session_part set data=json_set(data,'$.state.input.agent','general') where call_id='resume'`
			case "failed continuation":
				query = `update session_part set data=json_set(data,'$.state.status','error') where call_id='resume'`
			case "missing continuation timing":
				query = `update session_part set data=json_remove(data,'$.time.created') where call_id='resume'`
			case "child belongs elsewhere":
				query = `update session_v2 set directory='/other-run' where id='worker'`
			case "origin belongs elsewhere":
				query = `update session_v2 set directory='/other-run' where id='original'`
			}
			if query != "" {
				_, err := db.Exec(query)
				require.NoError(t, err)
			}

			progress, err := activity.Progress(t.Context(), base, "")

			require.NoError(t, err)
			valid := change == "verified continuation" || change == "running continuation" || change == "archived original" || change == "physical run path" || change == "QA continuation" || change == "reviewer continuation"
			if valid {
				require.Equal(t, time.UnixMilli(2000), progress.At)
				require.True(t, progress.Busy)
			} else {
				require.Equal(t, time.UnixMilli(1000), progress.At)
				require.False(t, progress.Busy)
			}
		})
	}
}

func TestActivity_OpenCodeExcludesCrossRunDescendants(t *testing.T) {
	t.Parallel()
	db, activity := activityStore(t)
	base := t.TempDir()
	tests.AddOpenCodeV2Session(t, db, tests.OpenCodeV2Session{ID: "coordinator", Directory: base, Created: 1})
	tests.AddOpenCodeV2Session(t, db, tests.OpenCodeV2Session{ID: "helper", Parent: "coordinator", Directory: "/other-run", Created: 2})
	addActivityTool(t, db, activityToolData{session: "coordinator", id: "current", updated: 1000, tool: shellCall("completed", "go test ./...")})
	addActivityTool(t, db, activityToolData{session: "helper", id: "outside", updated: 9000, tool: shellCall("running", "make test")})

	progress, err := activity.Progress(t.Context(), base, "")

	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(1000), progress.At)
	require.False(t, progress.Busy)
}

func TestActivity_OpenCodeCountsPatchEditsOfWorkFiles(t *testing.T) {
	// GPT models edit files only through the patch tool
	for name, c := range map[string]struct {
		patch string
		work  bool
	}{
		"added file":        {patch: "*** Begin Patch\n*** Add File: internal/app.go\n+package app\n*** End Patch", work: true},
		"updated file":      {patch: "*** Begin Patch\n*** Update File: run/status.json\n@@\n-a\n+b\n*** Update File: main.go\n@@\n-a\n+b\n*** End Patch", work: true},
		"run file only":     {patch: "*** Begin Patch\n*** Update File: run/plan.json\n@@\n-a\n+b\n*** End Patch"},
		"housekeeping only": {patch: "*** Begin Patch\n*** Add File: inbox.md\n+note\n*** End Patch"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, activity := activityStore(t)
			base := t.TempDir()
			tests.AddOpenCodeV2Session(t, db, tests.OpenCodeV2Session{ID: "coordinator", Directory: base, Created: 1})
			addActivityTool(t, db, activityToolData{session: "coordinator", id: "patch", updated: 3000, tool: tests.OpenCodeV2ToolData{Name: "patch", Status: "completed", Input: map[string]any{"patchText": c.patch}}})

			progress, err := activity.Progress(t.Context(), base, "")

			require.NoError(t, err)
			if c.work {
				require.Equal(t, time.UnixMilli(3000), progress.At)
			} else {
				require.True(t, progress.At.IsZero())
			}
			require.False(t, progress.Busy)
		})
	}
}

func TestActivity_OpenCodeReadsTheRecordedShellCallOfAGoogleRun(t *testing.T) {
	t.Parallel()
	db, activity := activityStore(t)
	// the private-server run on a Google model is the newest open coordinator of the recorded folder once the later one is archived
	_, err := db.Exec(`update session_v2 set time_archived=1 where id='ses_d81ba4cbcffeS6Tr3jQoBnHOzE'`)
	require.NoError(t, err)
	var updated int64
	require.NoError(t, db.QueryRow(`select time_updated from session_part where session_id='ses_d81bb3cc1ffeND45TDYUmV0ZlQ' and json_extract(data,'$.name')='shell'`).Scan(&updated))

	progress, err := activity.Progress(t.Context(), "/work/tmp/probe", "")

	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(updated), progress.At)
	require.False(t, progress.Busy)
	_, err = db.Exec(`update session_part set data=json_set(data,'$.state.status','running') where session_id='ses_d81bb3cc1ffeND45TDYUmV0ZlQ' and json_extract(data,'$.name')='shell'`)
	require.NoError(t, err)
	progress, err = activity.Progress(t.Context(), "/work/tmp/probe", "")
	require.NoError(t, err)
	require.True(t, progress.Busy)
}

func TestActivity_OpenCodeCancellationDoesNotExposePayloads(t *testing.T) {
	t.Parallel()
	_, activity := activityStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := activity.Progress(ctx, t.TempDir(), "")

	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, fmt.Sprint(err), "unrelated incomplete native payload")
}
