-- Validate the widened actor check constraints installed NOT VALID in migration 844.
-- Split into a separate migration so VALIDATE CONSTRAINT runs under
-- SHARE UPDATE EXCLUSIVE rather than holding ACCESS EXCLUSIVE from ADD CONSTRAINT.
ALTER TABLE issue VALIDATE CONSTRAINT issue_assignee_type_check;
ALTER TABLE comment VALIDATE CONSTRAINT comment_author_type_check;
