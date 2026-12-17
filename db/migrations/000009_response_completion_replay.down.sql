-- 000009_response_completion_replay: reverses the up migration. A response that a replay settled keeps its value, so the
-- previous guard simply stops allowing a second change.
SET lock_timeout = '5s';

CREATE OR REPLACE FUNCTION counterparty_response_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_user = 'tender_purge' THEN RETURN COALESCE(OLD, NEW); END IF;
  IF TG_OP = 'UPDATE' AND OLD.workflow_completion IS NULL AND NEW.workflow_completion IS NOT NULL
     AND to_jsonb(NEW) - 'workflow_completion' = to_jsonb(OLD) - 'workflow_completion' THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'immutable table %', TG_TABLE_NAME;
END $$;
