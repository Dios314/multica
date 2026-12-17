CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_autopilot_run_program_settle_pending
    ON autopilot_run (created_at ASC, id ASC)
    WHERE program_run_id IS NOT NULL
      AND (program_settle_state IS NULL OR program_settle_state = 'pending');
