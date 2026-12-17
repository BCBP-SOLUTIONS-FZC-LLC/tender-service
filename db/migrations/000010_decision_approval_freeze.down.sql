-- 000010_decision_approval_freeze: reverses the up migration.
SET lock_timeout = '5s';

DROP TRIGGER IF EXISTS decision_approval_slot_freeze ON decision_approval;
DROP FUNCTION IF EXISTS decision_approval_freeze();
