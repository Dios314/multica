CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_program_version_ws_program_ver
    ON program_version (workspace_id, program_id, version);
