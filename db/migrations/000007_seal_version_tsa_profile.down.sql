-- 000007_seal_version_tsa_profile: reverses the up migration.
SET lock_timeout = '5s';

ALTER TABLE artifact
  DROP COLUMN IF EXISTS tsa_profile;

ALTER TABLE submission_record
  DROP COLUMN IF EXISTS tsa_profile,
  DROP COLUMN IF EXISTS seal_version;

ALTER TABLE decision_record
  DROP COLUMN IF EXISTS tsa_profile,
  DROP COLUMN IF EXISTS seal_version;
