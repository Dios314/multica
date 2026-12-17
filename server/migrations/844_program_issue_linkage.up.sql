-- Link Programs to Issues and protect server-authored result comments.
-- The columns are deliberately nullable so existing assignments and comments
-- retain their original actor identity and historical Runs remain readable.

ALTER TABLE issue
    ADD COLUMN IF NOT EXISTS program_assignment_generation UUID;

ALTER TABLE comment
    ADD COLUMN IF NOT EXISTS program_run_id UUID;

ALTER TABLE program_run
    ADD COLUMN IF NOT EXISTS result_comment_id UUID,
    ADD COLUMN IF NOT EXISTS result_published_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS assignment_generation UUID;

-- Widen actor constraints NOT VALID so existing rows are not scanned under
-- ACCESS EXCLUSIVE. Migration 848 runs VALIDATE CONSTRAINT under a weaker lock.
ALTER TABLE issue DROP CONSTRAINT IF EXISTS issue_assignee_type_check;
ALTER TABLE issue ADD CONSTRAINT issue_assignee_type_check
    CHECK (assignee_type IN ('member', 'agent', 'squad', 'program')) NOT VALID;

ALTER TABLE comment DROP CONSTRAINT IF EXISTS comment_author_type_check;
ALTER TABLE comment ADD CONSTRAINT comment_author_type_check
    CHECK (author_type IN ('member', 'agent', 'system', 'plugin', 'program')) NOT VALID;
