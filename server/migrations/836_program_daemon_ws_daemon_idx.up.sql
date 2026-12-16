CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_program_daemon_ws_daemon
    ON program_daemon (workspace_id, daemon_id);
