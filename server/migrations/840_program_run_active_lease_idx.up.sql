CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_program_run_active_lease
    ON program_run (lease_expires_at)
    WHERE state IN ('claimed', 'running');
