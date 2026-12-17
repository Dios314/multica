DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM issue WHERE assignee_type = 'program' OR program_assignment_generation IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot reverse program issue linkage while program assignees exist';
    END IF;
    IF EXISTS (SELECT 1 FROM comment WHERE author_type = 'program' OR program_run_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot reverse program issue linkage while program result comments exist';
    END IF;
    IF EXISTS (SELECT 1 FROM program_run WHERE issue_id IS NOT NULL OR result_comment_id IS NOT NULL OR result_published_at IS NOT NULL OR assignment_generation IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot reverse program issue linkage while issue-linked runs exist';
    END IF;
END $$;

ALTER TABLE issue DROP CONSTRAINT IF EXISTS issue_assignee_type_check;
ALTER TABLE issue ADD CONSTRAINT issue_assignee_type_check
    CHECK (assignee_type IN ('member', 'agent', 'squad')) NOT VALID;
ALTER TABLE issue VALIDATE CONSTRAINT issue_assignee_type_check;

ALTER TABLE comment DROP CONSTRAINT IF EXISTS comment_author_type_check;
ALTER TABLE comment ADD CONSTRAINT comment_author_type_check
    CHECK (author_type IN ('member', 'agent', 'system', 'plugin')) NOT VALID;
ALTER TABLE comment VALIDATE CONSTRAINT comment_author_type_check;

ALTER TABLE comment DROP COLUMN IF EXISTS program_run_id;
ALTER TABLE issue DROP COLUMN IF EXISTS program_assignment_generation;
ALTER TABLE program_run
    DROP COLUMN IF EXISTS assignment_generation,
    DROP COLUMN IF EXISTS result_published_at,
    DROP COLUMN IF EXISTS result_comment_id;
