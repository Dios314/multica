CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_program_workflow_entry_current
    ON program_workflow_entry (workspace_id, issue_id, status_key)
    WHERE state = 'current';
