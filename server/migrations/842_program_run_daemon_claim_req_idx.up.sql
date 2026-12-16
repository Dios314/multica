CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_program_run_daemon_claim_req
    ON program_run (workspace_id, daemon_id, claim_request_id)
    WHERE claim_request_id IS NOT NULL;
