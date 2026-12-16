CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_program_run_ws_program_created
    ON program_run (workspace_id, program_id, created_at DESC, id DESC);
