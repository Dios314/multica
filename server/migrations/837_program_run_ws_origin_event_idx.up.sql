CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_program_run_ws_origin_event
    ON program_run (workspace_id, source_kind, source_id, event_id);
