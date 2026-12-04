-- +goose Up

-- One row per task artifact, keyed by its position in Task.artifacts. An
-- artifact event then rewrites only the artifact it changes. Before this table,
-- every streamed chunk rewrote the whole artifact list in session_task.data,
-- so write volume grew with the square of a task's artifact count.
--
-- session_task.data keeps the task without artifacts once a task has rows
-- here. Projections written earlier keep their artifacts inline until their
-- next write moves them.
CREATE TABLE session_task_artifact (
    history_id UUID    NOT NULL,
    task_id    TEXT    NOT NULL,
    ordinal    INTEGER NOT NULL CHECK (ordinal >= 0),
    data       BYTEA   NOT NULL,
    PRIMARY KEY (history_id, task_id, ordinal),
    FOREIGN KEY (history_id, task_id) REFERENCES session_task (history_id, id) ON DELETE CASCADE
);

-- +goose Down
-- Lossy for tasks written after the upgrade: their projections lose artifacts.
-- Task events keep every artifact update, so a replay can rebuild them.
DROP TABLE session_task_artifact;
