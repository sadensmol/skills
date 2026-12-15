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
)

func activityStore(t *testing.T) (*sql.DB, transcript.Activity) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.Exec(`create table session (
		id text primary key, project_id text, parent_id text, directory text,
		agent text, time_archived integer, time_created integer);
		create index session_parent_idx on session(parent_id);
		create index session_project_idx on session(project_id);
		create table message (id text primary key, session_id text, time_created integer, data text);
		create index message_session_time_created_id_idx on message(session_id,time_created,id);
		create table part (
		id text primary key, session_id text, message_id text,
		time_created integer, time_updated integer, data text);
		create index part_session_idx on part(session_id);
		create index part_message_id_id_idx on part(message_id,id);`)
	require.NoError(t, err)
	return db, transcript.Activity{OpenCodeDB: path}
}

func TestActivity_OpenCodeDoesNotReadOtherRunsPayloads(t *testing.T) {
	t.Parallel()
	db, activity := activityStore(t)
	base := t.TempDir()
	_, err := db.Exec(`insert into session(id,parent_id,directory,time_created) values
		('coordinator',null,?,1),('builder','coordinator',?,2),('other',null,'/other-run',3);
		insert into part(id,session_id,time_updated,data) values
		('outside','other',9000,'unrelated incomplete native payload'),
		('work','builder',2000,'{"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"make test"}}}');`, base, base)
	require.NoError(t, err)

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
			base := t.TempDir()
			_, err := db.Exec(`insert into session values
				('original','project',null,?,'main',null,1),
				('worker','project','original',?,'autopilot-builder',null,2),
				('sibling','project','original',?,'autopilot-qa',null,3),
				('coordinator','project',null,?,'main',null,10),
				('other','project',null,'/other-run','main',null,11);
				insert into part(id,session_id,time_updated,data) values
				('current','coordinator',1000,'{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"go test ./..."}}}'),
				('old','original',9000,'{"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"make test"}}}'),
				('sibling-work','sibling',10000,'{"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"make test"}}}'),
				('worker-work','worker',2000,'{"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"make test"}}}'),
				('launch','original',4,'{"type":"tool","tool":"task","state":{"status":"completed","input":{"subagent_type":"autopilot-builder"},"metadata":{"sessionId":"worker","parentSessionId":"original"},"time":{"start":2,"end":4}}}'),
				('resume','coordinator',12,'{"type":"tool","tool":"task","state":{"status":"completed","input":{"subagent_type":"autopilot-builder","task_id":"worker"},"metadata":{"sessionId":"worker","parentSessionId":"coordinator"},"time":{"start":11,"end":12}}}');`, base, base, base, base)
			require.NoError(t, err)
			query := ""
			switch change {
			case "running continuation":
				query = `update part set data=json_set(data,'$.state.status','running') where id='resume'`
			case "archived original":
				query = `update session set time_archived=9 where id='original'`
			case "QA continuation":
				query = `update part set data=json_set(data,'$.state.input.subagent_type','autopilot-qa') where id in ('launch','resume'); update session set agent='autopilot-qa' where id='worker'`
			case "reviewer continuation":
				query = `update part set data=json_set(data,'$.state.input.subagent_type','autopilot-reviewer') where id in ('launch','resume'); update session set agent='autopilot-reviewer' where id='worker'`
			case "physical run path":
				link := filepath.Join(t.TempDir(), "run-link")
				require.NoError(t, os.Symlink(base, link))
				base = link
			case "unbound report id":
				query = `update part set data='{"type":"tool","tool":"write","state":{"status":"completed","input":{"filePath":"run/builder-1.md","content":"worker"}}}' where id='resume'`
			case "missing original":
				query = `delete from part where id='launch'`
			case "duplicate original":
				query = `insert into part select 'duplicate',session_id,message_id,time_created,time_updated,data from part where id='launch'`
			case "original belongs elsewhere":
				query = `update part set session_id='other' where id='launch'`
			case "original parent mismatch":
				query = `update part set data=json_set(data,'$.state.metadata.parentSessionId','other') where id='launch'`
			case "original role mismatch":
				query = `update part set data=json_set(data,'$.state.input.subagent_type','autopilot-qa') where id='launch'`
			case "original is continuation":
				query = `update part set data=json_set(data,'$.state.input.task_id','worker') where id='launch'`
			case "original overlaps continuation":
				query = `update part set data=json_set(data,'$.state.time.end',15) where id='launch'`
			case "failed original":
				query = `update part set data=json_set(data,'$.state.status','error') where id='launch'`
			case "continuation parent mismatch":
				query = `update part set data=json_set(data,'$.state.metadata.parentSessionId','other') where id='resume'`
			case "continuation child mismatch":
				query = `update part set data=json_set(data,'$.state.metadata.sessionId','sibling') where id='resume'`
			case "continuation role mismatch":
				query = `update part set data=json_set(data,'$.state.input.subagent_type','general') where id='resume'`
			case "failed continuation":
				query = `update part set data=json_set(data,'$.state.status','error') where id='resume'`
			case "missing continuation timing":
				query = `update part set data=json_remove(data,'$.state.time.start') where id='resume'`
			case "child belongs elsewhere":
				query = `update session set directory='/other-run' where id='worker'`
			case "origin belongs elsewhere":
				query = `update session set directory='/other-run' where id='original'`
			}
			if query != "" {
				_, err = db.Exec(query)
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
	_, err := db.Exec(`insert into session(id,parent_id,directory,time_created) values
		('coordinator',null,?,1),('helper','coordinator','/other-run',2);
		insert into part(id,session_id,time_updated,data) values
		('current','coordinator',1000,'{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"go test ./..."}}}'),
		('outside','helper',9000,'{"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"make test"}}}');`, base)
	require.NoError(t, err)

	progress, err := activity.Progress(t.Context(), base, "")

	require.NoError(t, err)
	require.Equal(t, time.UnixMilli(1000), progress.At)
	require.False(t, progress.Busy)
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
