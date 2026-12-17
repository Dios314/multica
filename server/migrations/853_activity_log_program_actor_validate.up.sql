-- Validate the widened activity actor check installed NOT VALID in migration
-- 852, under SHARE UPDATE EXCLUSIVE rather than the ACCESS EXCLUSIVE lock
-- ADD CONSTRAINT holds.
ALTER TABLE activity_log VALIDATE CONSTRAINT activity_log_actor_type_check;
