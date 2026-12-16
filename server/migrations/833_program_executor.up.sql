-- Workspace-scoped reusable Bash Programs, immutable encrypted versions,
-- authorized Bash daemons, and durable Runs.
--
-- No foreign keys or cascades: scoped workspace deletion runs in application
-- queries, and uniqueness / lookup indexes live in single-statement concurrent
-- index migrations (834-843).

CREATE TABLE IF NOT EXISTS program (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL,
    name TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 120),
    normalized_name TEXT NOT NULL CHECK (char_length(normalized_name) BETWEEN 1 AND 120),
    description TEXT NOT NULL DEFAULT '',
    current_version BIGINT NOT NULL CHECK (current_version >= 1),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_by UUID NOT NULL,
    updated_by UUID NOT NULL,
    disabled_at TIMESTAMPTZ,
    disabled_by UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS program_version (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL,
    program_id UUID NOT NULL,
    version BIGINT NOT NULL CHECK (version >= 1),
    source_sealed BYTEA NOT NULL,
    source_sha256 TEXT NOT NULL CHECK (source_sha256 ~ '^[0-9a-f]{64}$'),
    source_bytes INT NOT NULL CHECK (source_bytes >= 1),
    created_by UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS program_daemon (
    workspace_id UUID NOT NULL,
    daemon_id TEXT NOT NULL CHECK (char_length(btrim(daemon_id)) >= 1),
    owner_id UUID NOT NULL,
    device_name TEXT NOT NULL DEFAULT '',
    bash_supported BOOLEAN NOT NULL DEFAULT TRUE,
    visibility TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('private', 'public')),
    shared_with UUID[] NOT NULL DEFAULT '{}',
    authorized_paths TEXT[] NOT NULL DEFAULT '{}',
    claim_scan_cursor_created_at TIMESTAMPTZ,
    claim_scan_cursor_id UUID,
    resource_scan_cursor_created_at TIMESTAMPTZ,
    resource_scan_cursor_id UUID,
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS program_run (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL,
    program_id UUID NOT NULL,
    program_version BIGINT NOT NULL CHECK (program_version >= 1),
    source_sha256 TEXT NOT NULL CHECK (source_sha256 ~ '^[0-9a-f]{64}$'),
    project_id UUID NOT NULL,
    project_resource_id UUID NOT NULL,
    resource_fingerprint TEXT NOT NULL,
    daemon_id TEXT NOT NULL,
    daemon_owner_id UUID NOT NULL,
    source_kind TEXT NOT NULL CHECK (source_kind IN ('manual', 'issue', 'workflow', 'autopilot')),
    source_id TEXT NOT NULL CHECK (char_length(source_id) BETWEEN 1 AND 255),
    event_id TEXT NOT NULL CHECK (char_length(event_id) BETWEEN 1 AND 255),
    issue_id UUID,
    target_fingerprint BYTEA NOT NULL,
    initiator_actor_type TEXT NOT NULL,
    initiator_actor_id UUID NOT NULL,
    initiator_user_id UUID NOT NULL,
    initiating_principal_ids UUID[] NOT NULL DEFAULT '{}',
    state TEXT NOT NULL
        CHECK (state IN ('queued', 'claimed', 'running', 'succeeded', 'failed', 'cancelled', 'expired')),
    claim_id UUID,
    claim_request_id TEXT,
    lease_token_hash TEXT,
    lease_claimed_at TIMESTAMPTZ,
    lease_expires_at TIMESTAMPTZ,
    start_consumed_at TIMESTAMPTZ,
    execution_deadline_at TIMESTAMPTZ,
    cancel_requested_at TIMESTAMPTZ,
    cancelled_by_actor_type TEXT,
    cancelled_by_actor_id UUID,
    started_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    result_stdout TEXT NOT NULL DEFAULT '',
    result_stderr TEXT NOT NULL DEFAULT '',
    result_exitcode INT,
    result_stdout_truncated BOOLEAN NOT NULL DEFAULT FALSE,
    result_stderr_truncated BOOLEAN NOT NULL DEFAULT FALSE,
    result_reason TEXT NOT NULL DEFAULT '',
    result_digest TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS program_claim_request (
    daemon_id TEXT NOT NULL CHECK (char_length(btrim(daemon_id)) >= 1),
    daemon_owner_id UUID NOT NULL,
    claim_request_id TEXT NOT NULL CHECK (char_length(btrim(claim_request_id)) BETWEEN 1 AND 255),
    workspace_id UUID NOT NULL,
    run_id UUID NOT NULL,
    claim_id UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (daemon_id, daemon_owner_id, claim_request_id)
);
