CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_program_ws_normalized_name
    ON program (workspace_id, normalized_name);
