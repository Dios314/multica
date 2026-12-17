-- Validate the widened Autopilot assignee check installed NOT VALID in
-- migration 854, under SHARE UPDATE EXCLUSIVE rather than the ACCESS EXCLUSIVE
-- lock ADD CONSTRAINT holds.
ALTER TABLE autopilot VALIDATE CONSTRAINT autopilot_assignee_type_check;
