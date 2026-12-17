CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_program_run_issue_pending_result
    ON program_run (updated_at ASC, id ASC)
    WHERE issue_id IS NOT NULL
      AND result_comment_id IS NULL
      AND result_published_at IS NULL
      AND state IN ('succeeded', 'failed', 'cancelled', 'expired');
