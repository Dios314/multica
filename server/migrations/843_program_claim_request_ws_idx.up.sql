CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_program_claim_request_ws
    ON program_claim_request (workspace_id);
