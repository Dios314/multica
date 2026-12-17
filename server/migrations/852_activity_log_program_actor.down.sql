DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM activity_log WHERE actor_type = 'program') THEN
        RAISE EXCEPTION 'cannot reverse the program actor while program activity rows exist';
    END IF;
END $$;

ALTER TABLE activity_log DROP CONSTRAINT IF EXISTS activity_log_actor_type_check;
ALTER TABLE activity_log ADD CONSTRAINT activity_log_actor_type_check
    CHECK (actor_type IN ('member', 'agent', 'system')) NOT VALID;
ALTER TABLE activity_log VALIDATE CONSTRAINT activity_log_actor_type_check;
