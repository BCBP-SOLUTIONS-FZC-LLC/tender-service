-- 000009_response_completion_replay: a Tender Admin's replay of a failed outside answer (LLD §7.1.30 step 4, §7.4.18
-- steps 12 to 14) may settle `workflow_completion` once more, from `failed` to `completed` or `none`. It stays the only
-- column of an immutable response that changes after the commit: from NULL once, and from `failed` once more.
SET lock_timeout = '5s';

CREATE OR REPLACE FUNCTION counterparty_response_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_user = 'tender_purge' THEN RETURN COALESCE(OLD, NEW); END IF;
  IF TG_OP = 'UPDATE' AND to_jsonb(NEW) - 'workflow_completion' = to_jsonb(OLD) - 'workflow_completion'
     AND ((OLD.workflow_completion IS NULL AND NEW.workflow_completion IS NOT NULL)
          OR (OLD.workflow_completion = 'failed' AND NEW.workflow_completion IN ('completed', 'none'))) THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'immutable table %', TG_TABLE_NAME;
END $$;
