package database

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
)

// Task artifacts are stored one row per position in session_task_artifact, so
// an artifact event rewrites only the artifact it changes. session_task.data
// holds the rest of the task. Projections written before the table existed
// keep their artifacts inline until their next write; reads use the rows when
// a task has any.

// artifactMarshal is deterministic so an unchanged artifact keeps its stored
// bytes and its write is skipped.
var artifactMarshal = proto.MarshalOptions{Deterministic: true}

type taskKey struct {
	HistoryID uuid.UUID
	TaskID    string
}

// saveTaskProjection inserts or replaces current task state while preserving existing
// creation and snapshot metadata. Artifacts go to their own rows; the returned
// row's Data excludes them. Callers validate the transition and persist its
// events in the same transaction.
func saveTaskProjection(ctx context.Context, db dbExecutor, historyID uuid.UUID, taskID, state string, statusTimestamp *time.Time, task *a2apb.Task) (sessionTaskRow, error) {
	data, err := marshalWithoutArtifacts(task)
	if err != nil {
		return sessionTaskRow{}, err
	}
	row, err := queryOne(ctx, db, `
		INSERT INTO session_task (history_id, id, state, status_timestamp, data)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (history_id, id) DO UPDATE SET
		    state = EXCLUDED.state,
		    status_timestamp = EXCLUDED.status_timestamp,
		    data = EXCLUDED.data
		RETURNING history_id, id, state, status_timestamp, data, created_at, snapshot_atespace, snapshot_uri, snapshot_fidelity, history_sequence, position
	`, pgx.RowToStructByName[sessionTaskRow], historyID, taskID, state, statusTimestamp, data)
	if err != nil {
		return sessionTaskRow{}, err
	}
	if err := saveTaskArtifacts(ctx, db, historyID, taskID, task.Artifacts); err != nil {
		return sessionTaskRow{}, fmt.Errorf("store Session task %s artifacts: %w", taskID, err)
	}
	return row, nil
}

// marshalWithoutArtifacts encodes task with an empty artifact list. It restores
// the caller's list before returning.
func marshalWithoutArtifacts(task *a2apb.Task) ([]byte, error) {
	artifacts := task.Artifacts
	task.Artifacts = nil
	defer func() { task.Artifacts = artifacts }()
	return proto.Marshal(task)
}

// saveTaskArtifacts makes the task's artifact rows match artifacts. It writes
// only positions whose content changed and deletes positions past the end. The
// task row must already exist.
func saveTaskArtifacts(ctx context.Context, db dbExecutor, historyID uuid.UUID, taskID string, artifacts []*a2apb.Artifact) error {
	type storedHash struct {
		Ordinal int32
		Hash    []byte
	}
	stored, err := queryMany(ctx, db, `
		SELECT ordinal, sha256(data) AS hash FROM session_task_artifact
		WHERE history_id = $1 AND task_id = $2
	`, pgx.RowToStructByName[storedHash], historyID, taskID)
	if err != nil {
		return err
	}
	hashes := make(map[int32][]byte, len(stored))
	for _, row := range stored {
		hashes[row.Ordinal] = row.Hash
	}
	for i, artifact := range artifacts {
		data, err := artifactMarshal.Marshal(artifact)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		if bytes.Equal(hashes[int32(i)], sum[:]) {
			continue
		}
		if err := execSQL(ctx, db, `
			INSERT INTO session_task_artifact (history_id, task_id, ordinal, data)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (history_id, task_id, ordinal) DO UPDATE SET data = EXCLUDED.data
		`, historyID, taskID, int32(i), data); err != nil {
			return err
		}
	}
	if len(stored) > len(artifacts) {
		return execSQL(ctx, db, `
			DELETE FROM session_task_artifact WHERE history_id = $1 AND task_id = $2 AND ordinal >= $3
		`, historyID, taskID, int32(len(artifacts)))
	}
	return nil
}

// loadTaskArtifacts returns the stored artifacts of each task in position order.
// Tasks without artifact rows are absent from the result.
func loadTaskArtifacts(ctx context.Context, db dbExecutor, keys []taskKey) (map[taskKey][][]byte, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	historyIDs := make([]uuid.UUID, len(keys))
	taskIDs := make([]string, len(keys))
	for i, key := range keys {
		historyIDs[i], taskIDs[i] = key.HistoryID, key.TaskID
	}
	type artifactRow struct {
		HistoryID uuid.UUID
		TaskID    string
		Data      []byte
	}
	rows, err := queryMany(ctx, db, `
		SELECT a.history_id, a.task_id, a.data
		FROM unnest($1::uuid[], $2::text[]) AS k(history_id, task_id)
		JOIN session_task_artifact a ON a.history_id = k.history_id AND a.task_id = k.task_id
		ORDER BY a.history_id, a.task_id, a.ordinal
	`, pgx.RowToStructByName[artifactRow], historyIDs, taskIDs)
	if err != nil {
		return nil, fmt.Errorf("read Session task artifacts: %w", err)
	}
	result := make(map[taskKey][][]byte)
	for _, row := range rows {
		key := taskKey{row.HistoryID, row.TaskID}
		result[key] = append(result[key], row.Data)
	}
	return result, nil
}

// withArtifacts returns task data with its artifact list replaced by stored
// artifacts. Inline artifacts win: this code never writes them, so they come
// from an older controller that wrote after the rows, during a rolling update
// or a rollback. Its next write here moves them to rows.
func withArtifacts(data []byte, artifacts [][]byte) ([]byte, error) {
	if len(artifacts) == 0 {
		return data, nil
	}
	var task a2apb.Task
	if err := proto.Unmarshal(data, &task); err != nil {
		return nil, fmt.Errorf("decode stored task: %w", err)
	}
	if len(task.Artifacts) > 0 {
		return data, nil
	}
	task.Artifacts = make([]*a2apb.Artifact, len(artifacts))
	for i, raw := range artifacts {
		task.Artifacts[i] = &a2apb.Artifact{}
		if err := proto.Unmarshal(raw, task.Artifacts[i]); err != nil {
			return nil, fmt.Errorf("decode stored task artifact: %w", err)
		}
	}
	return proto.Marshal(&task)
}

// taskDataWithArtifacts reads one task's artifacts and returns its complete data.
func taskDataWithArtifacts(ctx context.Context, db dbExecutor, historyID uuid.UUID, taskID string, data []byte) ([]byte, error) {
	key := taskKey{historyID, taskID}
	artifacts, err := loadTaskArtifacts(ctx, db, []taskKey{key})
	if err != nil {
		return nil, err
	}
	return withArtifacts(data, artifacts[key])
}

// attachTaskArtifacts replaces each row's Data with the complete task data.
func attachTaskArtifacts(ctx context.Context, db dbExecutor, rows []sessionTaskRow) error {
	keys := make([]taskKey, len(rows))
	for i, row := range rows {
		keys[i] = taskKey{row.HistoryID, row.ID}
	}
	artifacts, err := loadTaskArtifacts(ctx, db, keys)
	if err != nil {
		return err
	}
	for i := range rows {
		if rows[i].Data, err = withArtifacts(rows[i].Data, artifacts[keys[i]]); err != nil {
			return err
		}
	}
	return nil
}
