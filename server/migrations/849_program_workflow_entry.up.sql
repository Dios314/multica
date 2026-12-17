-- Durable Program workflow step entries.
--
-- One row per genuine entry of an issue into a workflow step whose handler is
-- a saved Program. The row pins the workflow, the step status, the Program and
-- the script version it was admitted with, so later edits to the workflow or
-- the Program cannot change what runs or what an old report may decide.
--
-- No foreign keys or cascades: scoped workspace deletion runs in application
-- queries, and uniqueness / lookup indexes live in single-statement concurrent
-- index migrations (850-851).

CREATE TABLE IF NOT EXISTS program_workflow_entry (
    id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL,
    issue_id UUID NOT NULL,
    workflow_id UUID NOT NULL,
    status_key TEXT NOT NULL CHECK (char_length(btrim(status_key)) BETWEEN 1 AND 120),
    program_id UUID NOT NULL,
    program_version BIGINT CHECK (program_version IS NULL OR program_version >= 1),
    next_status_key TEXT NOT NULL DEFAULT '',
    back_status_key TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('current', 'stale')),
    outcome TEXT NOT NULL CHECK (outcome IN ('awaiting', 'pending', 'applied', 'failed', 'blocked')),
    reason TEXT NOT NULL DEFAULT '',
    run_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
