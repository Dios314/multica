CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_comment_program_run
    ON comment (program_run_id)
    WHERE program_run_id IS NOT NULL;
