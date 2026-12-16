CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_program_run_ws_issue
    ON program_run (workspace_id, issue_id)
    WHERE issue_id IS NOT NULL;
