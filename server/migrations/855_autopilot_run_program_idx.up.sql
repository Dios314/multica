CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_autopilot_run_program_run_id
    ON autopilot_run (program_run_id)
    WHERE program_run_id IS NOT NULL;
