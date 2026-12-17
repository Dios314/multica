CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_program_workflow_entry_pending
    ON program_workflow_entry (updated_at ASC, id ASC)
    WHERE state = 'current'
      AND run_id IS NOT NULL
      AND outcome IN ('awaiting', 'pending');
