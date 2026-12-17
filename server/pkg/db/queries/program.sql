-- Queries for workspace Programs, immutable script versions, Bash daemons, and Runs.

-- name: CreateProgram :one
INSERT INTO program (
    id, workspace_id, name, normalized_name, description,
    current_version, revision, created_by, updated_by
) VALUES (
    $1, $2, $3, $4, $5,
    1, 1, $6, $6
)
RETURNING *;

-- name: CreateProgramVersion :one
INSERT INTO program_version (
    id, workspace_id, program_id, version,
    source_sealed, source_sha256, source_bytes, created_by
) VALUES (
    $1, $2, $3, $4,
    $5, $6, $7, $8
)
RETURNING *;

-- name: GetProgramInWorkspace :one
SELECT *
FROM program
WHERE workspace_id = $1 AND id = $2;

-- name: GetProgramInWorkspaceForUpdate :one
SELECT *
FROM program
WHERE workspace_id = $1 AND id = $2
FOR UPDATE;

-- name: GetProgramByNormalizedName :one
SELECT *
FROM program
WHERE workspace_id = $1 AND normalized_name = $2;

-- name: ListProgramsInWorkspace :many
SELECT *
FROM program
WHERE workspace_id = $1
  AND (sqlc.narg('name_query')::text IS NULL
       OR normalized_name LIKE '%' || sqlc.narg('name_query')::text || '%')
  AND (sqlc.arg('include_disabled')::boolean OR disabled_at IS NULL)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('limit')::int OFFSET sqlc.arg('offset')::int;

-- name: UpdateProgramMetadata :one
UPDATE program
SET name = $3,
    normalized_name = $4,
    description = $5,
    current_version = $6,
    revision = revision + 1,
    updated_by = $7,
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND revision = $8
RETURNING *;

-- name: DisableProgram :one
UPDATE program
SET disabled_at = now(),
    disabled_by = $3,
    revision = revision + 1,
    updated_by = $3,
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND revision = $4
  AND disabled_at IS NULL
RETURNING *;

-- name: GetProgramVersion :one
SELECT *
FROM program_version
WHERE workspace_id = $1 AND program_id = $2 AND version = $3;

-- name: UpsertProgramDaemon :one
INSERT INTO program_daemon (
    workspace_id, daemon_id, owner_id, device_name,
    bash_supported, visibility, shared_with, authorized_paths, last_seen_at
) VALUES (
    $1, $2, $3, $4,
    $5, $6, $7, $8, now()
)
ON CONFLICT (workspace_id, daemon_id) DO UPDATE SET
    device_name = EXCLUDED.device_name,
    bash_supported = EXCLUDED.bash_supported,
    visibility = EXCLUDED.visibility,
    shared_with = EXCLUDED.shared_with,
    authorized_paths = EXCLUDED.authorized_paths,
    claim_scan_cursor_created_at = CASE
        WHEN program_daemon.bash_supported IS DISTINCT FROM EXCLUDED.bash_supported
          OR program_daemon.visibility IS DISTINCT FROM EXCLUDED.visibility
          OR program_daemon.shared_with IS DISTINCT FROM EXCLUDED.shared_with
          OR program_daemon.authorized_paths IS DISTINCT FROM EXCLUDED.authorized_paths
        THEN NULL
        ELSE program_daemon.claim_scan_cursor_created_at
    END,
    claim_scan_cursor_id = CASE
        WHEN program_daemon.bash_supported IS DISTINCT FROM EXCLUDED.bash_supported
          OR program_daemon.visibility IS DISTINCT FROM EXCLUDED.visibility
          OR program_daemon.shared_with IS DISTINCT FROM EXCLUDED.shared_with
          OR program_daemon.authorized_paths IS DISTINCT FROM EXCLUDED.authorized_paths
        THEN NULL
        ELSE program_daemon.claim_scan_cursor_id
    END,
    last_seen_at = now(),
    updated_at = now()
WHERE program_daemon.owner_id = EXCLUDED.owner_id
RETURNING *;

-- name: GetProgramDaemon :one
SELECT *
FROM program_daemon
WHERE workspace_id = $1 AND daemon_id = $2;

-- name: GetProgramDaemonForUpdate :one
SELECT *
FROM program_daemon
WHERE workspace_id = $1 AND daemon_id = $2
FOR UPDATE;

-- name: UpdateProgramDaemonClaimScanCursor :exec
UPDATE program_daemon
SET claim_scan_cursor_created_at = $3,
    claim_scan_cursor_id = $4,
    updated_at = now()
WHERE workspace_id = $1
  AND daemon_id = $2;

-- name: ListProgramRunResourceScanPage :many
-- Page the queue before filtering on sharing so both the inspected prefix and
-- the number of resource checks are bounded, even when every Run is eligible.
SELECT id, created_at, NOT (initiating_principal_ids <@ sqlc.arg('allowed_principal_ids')::uuid[]) AS sharing_revoked
FROM program_run
WHERE workspace_id = sqlc.arg('workspace_id')
  AND daemon_id = sqlc.arg('daemon_id')
  AND state = 'queued'
  AND (created_at, id) > (
      COALESCE(sqlc.narg('after_created_at')::timestamptz, '-infinity'::timestamptz),
      COALESCE(sqlc.narg('after_id')::uuid, '00000000-0000-0000-0000-000000000000'::uuid)
  )
ORDER BY created_at, id
LIMIT sqlc.arg('page_size')::int;

-- name: UpdateProgramDaemonResourceScanCursor :exec
UPDATE program_daemon
SET resource_scan_cursor_created_at = $3,
    resource_scan_cursor_id = $4
WHERE workspace_id = $1 AND daemon_id = $2;

-- name: CreateProgramRun :one
INSERT INTO program_run (
    id, workspace_id, program_id, program_version, source_sha256,
    project_id, project_resource_id, resource_fingerprint, daemon_id, daemon_owner_id,
    source_kind, source_id, event_id, issue_id, assignment_generation, target_fingerprint,
    initiator_actor_type, initiator_actor_id, initiator_user_id, initiating_principal_ids,
    state
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9, $10,
    $11, $12, $13, $14, $15, $16,
    $17, $18, $19, $20,
    'queued'
)
RETURNING *;

-- name: InsertProgramRunOrNothing :one
-- Conflict-safe variant for admissions running inside an enclosing Issue or
-- comment transaction: a concurrent duplicate on the origin event returns no
-- rows instead of aborting the surrounding PostgreSQL transaction.
INSERT INTO program_run (
    id, workspace_id, program_id, program_version, source_sha256,
    project_id, project_resource_id, resource_fingerprint, daemon_id, daemon_owner_id,
    source_kind, source_id, event_id, issue_id, assignment_generation, target_fingerprint,
    initiator_actor_type, initiator_actor_id, initiator_user_id, initiating_principal_ids,
    state
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9, $10,
    $11, $12, $13, $14, $15, $16,
    $17, $18, $19, $20,
    'queued'
)
ON CONFLICT (workspace_id, source_kind, source_id, event_id) DO NOTHING
RETURNING *;

-- name: GetProgramRunIssueScope :one
-- Unlocked read of the immutable issue_id so daemon boundaries can acquire the
-- Issue row lock before locking program_run (matching Issue mutation lock order).
SELECT id, issue_id
FROM program_run
WHERE workspace_id = $1 AND id = $2;

-- name: ListProgramRunsByIDsInWorkspace :many
SELECT *
FROM program_run
WHERE workspace_id = $1
  AND id = ANY($2::uuid[]);

-- name: ListProgramsByIDsInWorkspace :many
SELECT *
FROM program
WHERE workspace_id = $1
  AND id = ANY($2::uuid[]);

-- name: GetProgramRunByOriginEvent :one
SELECT *
FROM program_run
WHERE workspace_id = $1
  AND source_kind = $2
  AND source_id = $3
  AND event_id = $4;

-- name: ListProgramRunsByOriginPrefix :many
SELECT *
FROM program_run
WHERE workspace_id = $1
  AND source_kind = $2
  AND source_id = $3
  AND event_id LIKE $4 || '%'
ORDER BY created_at ASC, id ASC;

-- name: GetProgramRunInWorkspace :one
SELECT *
FROM program_run
WHERE workspace_id = $1 AND id = $2;

-- name: GetProgramRunInWorkspaceForUpdate :one
SELECT
    r.*,
    (r.state IN ('claimed', 'running') AND r.lease_expires_at IS NOT NULL AND r.lease_expires_at <= now())::boolean AS lease_expired,
    (r.state = 'running' AND r.execution_deadline_at IS NOT NULL AND r.execution_deadline_at <= now())::boolean AS execution_expired
FROM program_run r
WHERE r.workspace_id = $1 AND r.id = $2
FOR UPDATE;

-- name: ListProgramRunsByProgram :many
SELECT *
FROM program_run
WHERE workspace_id = $1 AND program_id = $2
ORDER BY created_at DESC, id DESC
LIMIT $3 OFFSET $4;

-- name: LockProgramClaimRequest :exec
SELECT pg_advisory_xact_lock(hashtext(sqlc.arg('daemon_id')::text), hashtext(sqlc.arg('claim_request_id')::text));

-- name: GetProgramClaimRequest :one
SELECT *
FROM program_claim_request
WHERE daemon_id = $1
  AND daemon_owner_id = $2
  AND claim_request_id = $3
FOR UPDATE;

-- name: InsertProgramClaimRequest :one
INSERT INTO program_claim_request (
    daemon_id, daemon_owner_id, claim_request_id, workspace_id, run_id, claim_id
) VALUES (
    $1, $2, $3, $4, $5, $6
)
RETURNING *;

-- name: ListClaimableProgramRunKeysFirstPage :many
SELECT id, created_at, issue_id
FROM program_run
WHERE workspace_id = $1
  AND daemon_id = $2
  AND (
      state = 'queued'
      OR (state = 'claimed' AND start_consumed_at IS NULL AND lease_expires_at IS NOT NULL AND lease_expires_at <= now())
  )
  AND (
      sqlc.arg('daemon_is_public')::boolean
      OR daemon_owner_id <> sqlc.arg('daemon_owner_id')::uuid
      OR cardinality(initiating_principal_ids) = 0
      OR initiating_principal_ids <@ sqlc.arg('allowed_principal_ids')::uuid[]
  )
ORDER BY created_at ASC, id ASC
LIMIT 32;

-- name: ListClaimableProgramRunKeysAfter :many
SELECT id, created_at, issue_id
FROM program_run
WHERE workspace_id = $1
  AND daemon_id = $2
  AND (
      state = 'queued'
      OR (state = 'claimed' AND start_consumed_at IS NULL AND lease_expires_at IS NOT NULL AND lease_expires_at <= now())
  )
  AND (
      sqlc.arg('daemon_is_public')::boolean
      OR daemon_owner_id <> sqlc.arg('daemon_owner_id')::uuid
      OR cardinality(initiating_principal_ids) = 0
      OR initiating_principal_ids <@ sqlc.arg('allowed_principal_ids')::uuid[]
  )
  AND (created_at, id) > (sqlc.arg('after_created_at')::timestamptz, sqlc.arg('after_id')::uuid)
ORDER BY created_at ASC, id ASC
LIMIT 32;

-- name: LockClaimableProgramRunForUpdateSkipLocked :one
SELECT *
FROM program_run
WHERE workspace_id = $1
  AND id = $2
  AND daemon_id = $3
  AND (
      state = 'queued'
      OR (state = 'claimed' AND start_consumed_at IS NULL AND lease_expires_at IS NOT NULL AND lease_expires_at <= now())
  )
FOR UPDATE SKIP LOCKED;

-- name: ClaimProgramRun :one
UPDATE program_run
SET state = 'claimed',
    claim_id = $3,
    claim_request_id = $4,
    lease_token_hash = $5,
    lease_claimed_at = now(),
    lease_expires_at = now() + make_interval(secs => sqlc.arg('lease_seconds')::double precision),
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND (
      state = 'queued'
      OR (state = 'claimed' AND start_consumed_at IS NULL AND lease_expires_at IS NOT NULL AND lease_expires_at <= now())
  )
RETURNING *;

-- name: RefreshUnstartedProgramRunClaimLease :one
UPDATE program_run
SET lease_token_hash = $4,
    lease_expires_at = now() + make_interval(secs => sqlc.arg('lease_seconds')::double precision),
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND claim_id = $3
  AND state = 'claimed'
  AND start_consumed_at IS NULL
  AND cancel_requested_at IS NULL
  AND lease_expires_at IS NOT NULL
  AND lease_expires_at > now()
RETURNING *;

-- name: StartProgramRun :one
UPDATE program_run
SET state = 'running',
    start_consumed_at = now(),
    started_at = now(),
    lease_expires_at = now() + make_interval(secs => sqlc.arg('lease_seconds')::double precision),
    execution_deadline_at = now() + make_interval(secs => sqlc.arg('timeout_seconds')::double precision),
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND daemon_id = $3
  AND claim_id = $4
  AND lease_token_hash = $5
  AND state = 'claimed'
  AND start_consumed_at IS NULL
  AND cancel_requested_at IS NULL
  AND lease_expires_at IS NOT NULL
  AND lease_expires_at > now()
RETURNING *;

-- name: RenewProgramRunLease :one
UPDATE program_run
SET lease_expires_at = LEAST(
        now() + make_interval(secs => sqlc.arg('lease_seconds')::double precision),
        COALESCE(execution_deadline_at, now() + make_interval(secs => sqlc.arg('lease_seconds')::double precision))
    ),
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND daemon_id = $3
  AND claim_id = $4
  AND lease_token_hash = $5
  AND state = 'running'
  AND lease_expires_at IS NOT NULL
  AND lease_expires_at > now()
  AND (execution_deadline_at IS NULL OR execution_deadline_at > now())
RETURNING *;

-- name: CancelQueuedOrUnstartedProgramRun :one
UPDATE program_run
SET state = 'cancelled',
    cancel_requested_at = COALESCE(cancel_requested_at, now()),
    cancelled_by_actor_type = $3,
    cancelled_by_actor_id = $4,
    finished_at = now(),
    result_exitcode = NULL,
    result_reason = 'cancelled',
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state IN ('queued', 'claimed')
  AND start_consumed_at IS NULL
RETURNING *;

-- name: RequestCancelRunningProgramRun :one
UPDATE program_run
SET cancel_requested_at = COALESCE(cancel_requested_at, now()),
    cancelled_by_actor_type = $3,
    cancelled_by_actor_id = $4,
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state = 'running'
RETURNING *;

-- name: CancelQueuedRunsForDisabledProgram :execrows
UPDATE program_run
SET state = 'cancelled',
    cancel_requested_at = COALESCE(cancel_requested_at, now()),
    cancelled_by_actor_type = 'member',
    cancelled_by_actor_id = $3,
    finished_at = now(),
    result_exitcode = NULL,
    result_reason = 'program_disabled',
    updated_at = now()
WHERE workspace_id = $1
  AND program_id = $2
  AND state IN ('queued', 'claimed')
  AND start_consumed_at IS NULL;

-- name: RequestCancelRunningRunsForDisabledProgram :execrows
UPDATE program_run
SET cancel_requested_at = COALESCE(cancel_requested_at, now()),
    cancelled_by_actor_type = 'member',
    cancelled_by_actor_id = $3,
    updated_at = now()
WHERE workspace_id = $1
  AND program_id = $2
  AND state = 'running';

-- name: SettleProgramRunTerminal :one
UPDATE program_run
SET state = $3,
    finished_at = now(),
    result_stdout = $4,
    result_stderr = $5,
    result_exitcode = $6,
    result_stdout_truncated = $7,
    result_stderr_truncated = $8,
    result_reason = $9,
    result_digest = $10,
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND state IN ('queued', 'claimed', 'running')
RETURNING *;

-- name: ExpireOverdueStartedProgramRuns :execrows
UPDATE program_run
SET state = 'expired',
    finished_at = now(),
    result_exitcode = NULL,
    result_reason = CASE
        WHEN execution_deadline_at IS NOT NULL AND execution_deadline_at <= now() THEN 'execution_deadline_exceeded'
        ELSE 'execution_lease_expired'
    END,
    updated_at = now()
WHERE state = 'running'
  AND (
      (lease_expires_at IS NOT NULL AND lease_expires_at <= now())
      OR (execution_deadline_at IS NOT NULL AND execution_deadline_at <= now())
  );

-- name: RequeueOverdueUnstartedProgramRuns :execrows
UPDATE program_run
SET state = 'queued',
    claim_id = NULL,
    claim_request_id = NULL,
    lease_token_hash = NULL,
    lease_claimed_at = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE state = 'claimed'
  AND start_consumed_at IS NULL
  AND lease_expires_at IS NOT NULL
  AND lease_expires_at <= now();

-- name: CountDaemonOtherOwnerRuntimes :one
SELECT count(*)::bigint
FROM agent_runtime
WHERE workspace_id = $1
  AND daemon_id = $2
  AND owner_id IS NOT NULL
  AND owner_id <> $3;

-- name: LockPendingProgramRunResult :one
SELECT *
FROM program_run
WHERE workspace_id = $1
  AND id = $2
  AND issue_id IS NOT NULL
  AND result_comment_id IS NULL
  AND result_published_at IS NULL
  AND state IN ('succeeded', 'failed', 'cancelled', 'expired')
FOR UPDATE SKIP LOCKED;

-- name: ListPendingProgramRunResults :many
SELECT *
FROM program_run
WHERE issue_id IS NOT NULL
  AND result_comment_id IS NULL
  AND result_published_at IS NULL
  AND state IN ('succeeded', 'failed', 'cancelled', 'expired')
ORDER BY updated_at ASC, id ASC
LIMIT $1;

-- name: MarkProgramRunResultPublished :one
UPDATE program_run
SET result_comment_id = $3,
    result_published_at = now(),
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND result_comment_id IS NULL
  AND result_published_at IS NULL
RETURNING *;

-- name: MarkProgramRunResultSkipped :one
UPDATE program_run
SET result_published_at = now(),
    updated_at = now()
WHERE workspace_id = $1
  AND id = $2
  AND result_comment_id IS NULL
  AND result_published_at IS NULL
RETURNING *;

-- name: CancelSupersededProgramAssignmentRuns :execrows
UPDATE program_run
SET state = 'cancelled',
    cancel_requested_at = COALESCE(cancel_requested_at, now()),
    cancelled_by_actor_type = $4,
    cancelled_by_actor_id = $5,
    finished_at = now(),
    result_exitcode = NULL,
    result_reason = 'assignment_superseded',
    updated_at = now()
WHERE workspace_id = $1
  AND issue_id = $2
  AND assignment_generation = $3
  AND state IN ('queued', 'claimed')
  AND start_consumed_at IS NULL;

-- name: RequestCancelSupersededProgramAssignmentRuns :execrows
UPDATE program_run
SET cancel_requested_at = COALESCE(cancel_requested_at, now()),
    cancelled_by_actor_type = $4,
    cancelled_by_actor_id = $5,
    updated_at = now()
WHERE workspace_id = $1
  AND issue_id = $2
  AND assignment_generation = $3
  AND state = 'running';

-- name: CancelProgramRunsForDeletedIssue :execrows
UPDATE program_run
SET state = CASE WHEN state IN ('queued', 'claimed') AND start_consumed_at IS NULL THEN 'cancelled' ELSE state END,
    cancel_requested_at = CASE WHEN state IN ('queued', 'claimed', 'running') THEN COALESCE(cancel_requested_at, now()) ELSE cancel_requested_at END,
    cancelled_by_actor_type = CASE WHEN state IN ('queued', 'claimed', 'running') THEN COALESCE(cancelled_by_actor_type, $3) ELSE cancelled_by_actor_type END,
    cancelled_by_actor_id = CASE WHEN state IN ('queued', 'claimed', 'running') THEN COALESCE(cancelled_by_actor_id, $4) ELSE cancelled_by_actor_id END,
    finished_at = CASE WHEN state IN ('queued', 'claimed') AND start_consumed_at IS NULL THEN now() ELSE finished_at END,
    result_exitcode = CASE WHEN state IN ('queued', 'claimed') AND start_consumed_at IS NULL THEN NULL ELSE result_exitcode END,
    result_reason = CASE WHEN state IN ('queued', 'claimed') AND start_consumed_at IS NULL THEN 'issue_deleted' ELSE result_reason END,
    result_published_at = COALESCE(result_published_at, now()),
    updated_at = now()
WHERE workspace_id = $1
  AND issue_id = $2;
