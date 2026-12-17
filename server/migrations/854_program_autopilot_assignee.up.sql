-- Program as an Autopilot assignee, the Autopilot run ↔ Program Run link, and
-- the durable settlement marker an Autopilot-created issue settles from.
--
-- The columns are deliberately nullable so existing Autopilots, triggers and
-- runs keep their current assignee and history; an Autopilot only becomes a
-- Program Autopilot when an editor saves one.
--
-- The widened assignee check is added NOT VALID so existing rows are not
-- scanned under ACCESS EXCLUSIVE. Migration 856 runs VALIDATE CONSTRAINT under
-- a weaker lock.
--
-- program_settle_state is the durable settlement marker: an occurrence whose
-- Run has not settled yet carries NULL, a terminal Run marks it 'pending', and
-- the drain resolves it to 'applied' or 'failed' exactly once.
--
-- No foreign keys or cascades: scoped workspace deletion runs in application
-- queries, and the lookup indexes live in single-statement concurrent index
-- migrations (855, 857).

ALTER TABLE autopilot DROP CONSTRAINT IF EXISTS autopilot_assignee_type_check;
ALTER TABLE autopilot ADD CONSTRAINT autopilot_assignee_type_check
    CHECK (assignee_type IN ('agent', 'squad', 'program')) NOT VALID;

ALTER TABLE autopilot_run
    ADD COLUMN IF NOT EXISTS program_run_id UUID,
    ADD COLUMN IF NOT EXISTS program_settle_state TEXT
        CHECK (program_settle_state IS NULL OR program_settle_state IN ('pending', 'applied', 'failed')),
    ADD COLUMN IF NOT EXISTS program_settle_reason TEXT NOT NULL DEFAULT '';
