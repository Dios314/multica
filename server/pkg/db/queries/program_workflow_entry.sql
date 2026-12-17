-- Queries for durable Program workflow step entries.
--
-- One row per genuine entry of an issue into a workflow step whose handler is a
-- saved Program. The row pins the workflow, step status, Program and script
-- version it was admitted with, so later edits cannot change what runs or what
-- an old report may decide.

-- name: InsertProgramWorkflowEntryOrNothing :one
-- Conflict-safe insert: a concurrent duplicate entry into the same step returns
-- no rows instead of aborting the enclosing issue write transaction, so the
-- caller reloads the current entry and replays its admission.
INSERT INTO program_workflow_entry (
    id, workspace_id, issue_id, workflow_id, status_key, program_id,
    next_status_key, back_status_key, state, outcome
) VALUES (
    $1, $2, $3, $4, $5, $6,
    $7, $8, 'current', 'awaiting'
)
ON CONFLICT (workspace_id, issue_id, status_key) WHERE state = 'current' DO NOTHING
RETURNING *;

-- name: GetCurrentProgramWorkflowEntry :one
SELECT *
FROM program_workflow_entry
WHERE workspace_id = $1
  AND issue_id = $2
  AND status_key = $3
  AND state = 'current';

-- name: GetProgramWorkflowEntryForUpdate :one
SELECT *
FROM program_workflow_entry
WHERE workspace_id = $1
  AND id = $2
FOR UPDATE;

-- name: GetProgramWorkflowEntryByRun :one
SELECT *
FROM program_workflow_entry
WHERE workspace_id = $1
  AND run_id = $2;

-- name: SetProgramWorkflowEntryRun :one
UPDATE program_workflow_entry
SET run_id = $3,
    program_version = $4,
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state = 'current'
  AND outcome = 'awaiting'
RETURNING *;

-- name: BlockProgramWorkflowEntry :one
UPDATE program_workflow_entry
SET outcome = 'blocked',
    reason = $3,
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state = 'current'
  AND outcome = 'awaiting'
  AND run_id IS NULL
RETURNING *;

-- name: ListCurrentProgramWorkflowEntriesForIssue :many
SELECT *
FROM program_workflow_entry
WHERE workspace_id = $1
  AND issue_id = $2
  AND state = 'current'
ORDER BY created_at ASC, id ASC;

-- name: MarkProgramWorkflowEntryStale :execrows
UPDATE program_workflow_entry
SET state = 'stale',
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state = 'current';

-- name: MarkProgramWorkflowEntryPendingForRun :execrows
UPDATE program_workflow_entry
SET outcome = 'pending',
    updated_at = now()
WHERE workspace_id = $1
  AND run_id = $2
  AND state = 'current'
  AND outcome = 'awaiting';

-- name: ListPendingProgramWorkflowEntries :many
-- Current entries whose admitted Run reached a terminal state and whose
-- transition has not been resolved yet. The join also covers an entry a
-- terminal path failed to mark pending, so a lost mark cannot strand it.
SELECT e.*
FROM program_workflow_entry e
JOIN program_run r
  ON r.id = e.run_id
 AND r.workspace_id = e.workspace_id
WHERE e.state = 'current'
  AND e.outcome IN ('awaiting', 'pending')
  AND r.state IN ('succeeded', 'failed', 'cancelled', 'expired')
ORDER BY e.updated_at ASC, e.id ASC
LIMIT $1;

-- name: SettleProgramWorkflowEntry :one
UPDATE program_workflow_entry
SET outcome = $3,
    reason = $4,
    state = $5,
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state = 'current'
  AND outcome IN ('awaiting', 'pending')
RETURNING *;

-- name: CancelProgramWorkflowEntryRun :execrows
UPDATE program_run
SET state = 'cancelled',
    cancel_requested_at = COALESCE(cancel_requested_at, now()),
    cancelled_by_actor_type = $3,
    cancelled_by_actor_id = $4,
    finished_at = now(),
    result_exitcode = NULL,
    result_reason = 'step_left',
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state IN ('queued', 'claimed')
  AND start_consumed_at IS NULL;

-- name: RequestCancelProgramWorkflowEntryRun :execrows
UPDATE program_run
SET cancel_requested_at = COALESCE(cancel_requested_at, now()),
    cancelled_by_actor_type = $3,
    cancelled_by_actor_id = $4,
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state = 'running';
