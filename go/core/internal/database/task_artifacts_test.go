package database

import (
	"fmt"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aevent"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/a2aproject/a2a-go/v2/a2apb/v1/pbconv"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// artifactTaskFixture returns a ready session, its history ID and a created task.
func artifactTaskFixture(t *testing.T) (*Client, dbExecutor, string, uuid.UUID, *a2a.Task) {
	t.Helper()
	pool := setupTestDB(t)
	client, ctx := NewClient(pool, "public"), t.Context()
	sessionFixture(t, client, ctx, "team-a", "revision", "assistant", "kagent")
	session, _, err := client.CreateSession(ctx, newSessionRequest(uuid.NewString(), "assistant", "kagent", "Artifacts"), uuid.NewString())
	require.NoError(t, err)
	_, err = markSessionReady(ctx, client, session.Id, "source.example")
	require.NoError(t, err)
	row, err := readSession(ctx, pool, session.Id)
	require.NoError(t, err)
	task := newSessionTask("task", "initial-message")
	task.ContextID = session.ContextId
	_, err = client.CreateRuntimeTask(ctx, session.Id, taskMutationHash("request hash"), task, "")
	require.NoError(t, err)
	return client, pool, session.Id, row.HistoryID, task
}

// artifactRowVersions returns each artifact row's transaction ID by position.
func artifactRowVersions(t *testing.T, db dbExecutor, historyID uuid.UUID) map[int32]string {
	t.Helper()
	type version struct {
		Ordinal int32
		Xmin    string
	}
	rows, err := queryMany(t.Context(), db, `
		SELECT ordinal, xmin::text AS xmin FROM session_task_artifact WHERE history_id = $1 AND task_id = 'task'
	`, pgx.RowToStructByName[version], historyID)
	require.NoError(t, err)
	versions := make(map[int32]string, len(rows))
	for _, row := range rows {
		versions[row.Ordinal] = row.Xmin
	}
	return versions
}

func storedTaskData(t *testing.T, db dbExecutor, historyID uuid.UUID) *a2apb.Task {
	t.Helper()
	data, err := queryOne(t.Context(), db, `SELECT data FROM session_task WHERE history_id = $1 AND id = 'task'`, pgx.RowTo[[]byte], historyID)
	require.NoError(t, err)
	stored := &a2apb.Task{}
	require.NoError(t, proto.Unmarshal(data, stored))
	return stored
}

func TestTaskArtifactEventsRewriteOnlyTheirArtifact(t *testing.T) {
	client, db, sessionID, historyID, task := artifactTaskFixture(t)
	ctx := t.Context()
	apply := func(event a2a.Event) {
		t.Helper()
		var err error
		task, err = a2aevent.ApplyUpdate(task, event)
		require.NoError(t, err)
		require.NoError(t, saveRuntimeTask(t, client, sessionID, task, event, nil))
	}
	for i := range 3 {
		apply(&a2a.TaskArtifactUpdateEvent{TaskID: task.ID, ContextID: task.ContextID,
			Artifact: &a2a.Artifact{ID: a2a.ArtifactID(fmt.Sprintf("tool-%d", i)), Parts: a2a.ContentParts{a2a.NewTextPart("start")}}})
	}
	before := artifactRowVersions(t, db, historyID)
	require.Len(t, before, 3)

	// Streaming into the middle artifact rewrites only its row.
	apply(&a2a.TaskArtifactUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Append: true,
		Artifact: &a2a.Artifact{ID: "tool-1", Parts: a2a.ContentParts{a2a.NewTextPart(" more")}}})
	after := artifactRowVersions(t, db, historyID)
	require.Equal(t, before[0], after[0])
	require.NotEqual(t, before[1], after[1])
	require.Equal(t, before[2], after[2])

	// A status update leaves every artifact row in place.
	apply(&a2a.TaskStatusUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Status: a2a.TaskStatus{State: a2a.TaskStateWorking}})
	require.Equal(t, after, artifactRowVersions(t, db, historyID))

	require.Empty(t, storedTaskData(t, db, historyID).Artifacts, "session_task.data must not repeat artifacts")
	got, err := client.GetSessionTask(ctx, sessionID, "task", nil)
	require.NoError(t, err)
	require.Equal(t, task.Artifacts, got.Artifacts)
	listed, _, err := client.ListSessionTasks(ctx, sessionID, "", "", nil, 10, nil)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, task.Artifacts, listed[0].Artifacts)

	// A task snapshot with fewer artifacts removes the rows past its end.
	snapshot := *task
	snapshot.Artifacts = task.Artifacts[:1]
	snapshot.History = nil
	apply(&snapshot)
	require.Len(t, artifactRowVersions(t, db, historyID), 1)
	got, err = client.GetSessionTask(ctx, sessionID, "task", nil)
	require.NoError(t, err)
	require.Equal(t, task.Artifacts, got.Artifacts)
}

// Projections written before artifact rows keep their artifacts inline. Reads
// return them, and the next write moves them to rows.
func TestInlineTaskArtifactsStayReadable(t *testing.T) {
	client, db, sessionID, historyID, task := artifactTaskFixture(t)
	ctx := t.Context()
	event := &a2a.TaskArtifactUpdateEvent{TaskID: task.ID, ContextID: task.ContextID,
		Artifact: &a2a.Artifact{ID: "result", Parts: a2a.ContentParts{a2a.NewTextPart("first")}}}
	task, err := a2aevent.ApplyUpdate(task, event)
	require.NoError(t, err)
	require.NoError(t, saveRuntimeTask(t, client, sessionID, task, event, nil))

	// Rewrite the projection in the earlier inline layout.
	full := storedTaskData(t, db, historyID)
	artifact := &a2apb.Artifact{}
	raw, err := queryOne(ctx, db, `SELECT data FROM session_task_artifact WHERE history_id = $1 AND task_id = 'task'`, pgx.RowTo[[]byte], historyID)
	require.NoError(t, err)
	require.NoError(t, proto.Unmarshal(raw, artifact))
	full.Artifacts = []*a2apb.Artifact{artifact}
	inline, err := proto.Marshal(full)
	require.NoError(t, err)
	require.NoError(t, execSQL(ctx, db, `DELETE FROM session_task_artifact WHERE history_id = $1`, historyID))
	require.NoError(t, execSQL(ctx, db, `UPDATE session_task SET data = $2 WHERE history_id = $1 AND id = 'task'`, historyID, inline))

	got, err := client.GetSessionTask(ctx, sessionID, "task", nil)
	require.NoError(t, err)
	require.Equal(t, task.Artifacts, got.Artifacts)

	next := &a2a.TaskArtifactUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Append: true,
		Artifact: &a2a.Artifact{ID: "result", Parts: a2a.ContentParts{a2a.NewTextPart(" second")}}}
	task, err = a2aevent.ApplyUpdate(task, next)
	require.NoError(t, err)
	require.NoError(t, saveRuntimeTask(t, client, sessionID, task, next, nil))
	require.Empty(t, storedTaskData(t, db, historyID).Artifacts)
	require.Len(t, artifactRowVersions(t, db, historyID), 1)
	got, err = client.GetSessionTask(ctx, sessionID, "task", nil)
	require.NoError(t, err)
	require.Equal(t, task.Artifacts, got.Artifacts)
}

// An older controller writes artifacts inline after this one wrote rows, during
// a rolling update or a rollback. Its newer list wins over the stale rows.
func TestInlineArtifactsWinOverStaleRows(t *testing.T) {
	client, db, sessionID, historyID, task := artifactTaskFixture(t)
	ctx := t.Context()
	event := &a2a.TaskArtifactUpdateEvent{TaskID: task.ID, ContextID: task.ContextID,
		Artifact: &a2a.Artifact{ID: "first", Parts: a2a.ContentParts{a2a.NewTextPart("one")}}}
	task, err := a2aevent.ApplyUpdate(task, event)
	require.NoError(t, err)
	require.NoError(t, saveRuntimeTask(t, client, sessionID, task, event, nil))

	// The older controller appends a second artifact inline; the row stays.
	second := &a2a.TaskArtifactUpdateEvent{TaskID: task.ID, ContextID: task.ContextID,
		Artifact: &a2a.Artifact{ID: "second", Parts: a2a.ContentParts{a2a.NewTextPart("two")}}}
	task, err = a2aevent.ApplyUpdate(task, second)
	require.NoError(t, err)
	wire, err := pbconv.ToProtoTask(task)
	require.NoError(t, err)
	wire.History = nil
	inline, err := proto.Marshal(wire)
	require.NoError(t, err)
	require.NoError(t, execSQL(ctx, db, `UPDATE session_task SET data = $2 WHERE history_id = $1 AND id = 'task'`, historyID, inline))
	require.Len(t, artifactRowVersions(t, db, historyID), 1)

	got, err := client.GetSessionTask(ctx, sessionID, "task", nil)
	require.NoError(t, err)
	require.Equal(t, task.Artifacts, got.Artifacts)

	// The next write here moves the inline list to rows.
	status := &a2a.TaskStatusUpdateEvent{TaskID: task.ID, ContextID: task.ContextID, Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
	task, err = a2aevent.ApplyUpdate(task, status)
	require.NoError(t, err)
	require.NoError(t, saveRuntimeTask(t, client, sessionID, task, status, nil))
	require.Empty(t, storedTaskData(t, db, historyID).Artifacts)
	require.Len(t, artifactRowVersions(t, db, historyID), 2)
	got, err = client.GetSessionTask(ctx, sessionID, "task", nil)
	require.NoError(t, err)
	require.Equal(t, task.Artifacts, got.Artifacts)
}
