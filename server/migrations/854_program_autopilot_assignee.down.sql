DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM autopilot WHERE assignee_type = 'program') THEN
        RAISE EXCEPTION 'cannot reverse program autopilot assignee while program autopilots exist';
    END IF;
    IF EXISTS (SELECT 1 FROM autopilot_run WHERE program_run_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot reverse program autopilot linkage while linked program runs exist';
    END IF;
END $$;

ALTER TABLE autopilot DROP CONSTRAINT IF EXISTS autopilot_assignee_type_check;
ALTER TABLE autopilot ADD CONSTRAINT autopilot_assignee_type_check
    CHECK (assignee_type IN ('agent', 'squad')) NOT VALID;
ALTER TABLE autopilot VALIDATE CONSTRAINT autopilot_assignee_type_check;

ALTER TABLE autopilot_run
    DROP COLUMN IF EXISTS program_settle_reason,
    DROP COLUMN IF EXISTS program_settle_state,
    DROP COLUMN IF EXISTS program_run_id;
