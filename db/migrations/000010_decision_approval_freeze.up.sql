-- 000010_decision_approval_freeze: a filled approval slot never changes, and a slot fills only while its decision
-- awaits approval (LLD §2.12.6, §7.4.9). The retention purge role keeps its right to change and delete a slot. A
-- cancelled decision keeps its slots open, and nothing else touches a filled one.
SET lock_timeout = '5s';

-- The trigger name sorts after decision_approval_move, so the move table answers first.
CREATE FUNCTION decision_approval_freeze() RETURNS trigger LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
BEGIN
  IF current_user = 'tender_purge' THEN RETURN COALESCE(NEW, OLD); END IF;
  IF OLD.approved_at IS NOT NULL THEN
    IF TG_OP = 'UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
    RAISE EXCEPTION 'a filled approval slot never changes' USING ERRCODE = 'check_violation';
  END IF;
  IF TG_OP = 'UPDATE' AND NEW.approved_at IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM decision_record d WHERE d.id = NEW.decision_id AND d.tenant_id = NEW.tenant_id AND d.state = 'awaiting_approval') THEN
    RAISE EXCEPTION 'the decision of slot % is not awaiting approval', NEW.id USING ERRCODE = 'check_violation';
  END IF;
  RETURN COALESCE(NEW, OLD);
END $$;

CREATE TRIGGER decision_approval_slot_freeze BEFORE UPDATE OR DELETE ON decision_approval
  FOR EACH ROW EXECUTE FUNCTION decision_approval_freeze();
