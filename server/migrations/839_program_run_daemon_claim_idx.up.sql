CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_program_run_daemon_claim
    ON program_run (workspace_id, daemon_id, created_at ASC, id ASC)
    WHERE state = 'queued';
