-- A Program workflow transition records the ordinary status change in the
-- issue's activity with the Program as its actor, so the activity log accepts
-- a program actor. Added NOT VALID so existing rows are not scanned under
-- ACCESS EXCLUSIVE; migration 853 runs VALIDATE CONSTRAINT under a weaker lock.

ALTER TABLE activity_log DROP CONSTRAINT IF EXISTS activity_log_actor_type_check;
ALTER TABLE activity_log ADD CONSTRAINT activity_log_actor_type_check
    CHECK (actor_type IN ('member', 'agent', 'system', 'program')) NOT VALID;
