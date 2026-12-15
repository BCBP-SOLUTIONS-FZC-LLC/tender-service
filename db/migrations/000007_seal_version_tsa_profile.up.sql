-- 000007_seal_version_tsa_profile: the sealing library's seal records the format version and the timestamp authority
-- profile beside the key version, and the stored seal keeps both so a later verification reads the bundle and the rules
-- the seal was made under. Expand-only: an image of the previous version never reads or writes the new columns, and each
-- takes the library's first format and its one profile as default, so no row is rewritten and the freeze triggers of the
-- sealed rows stay untouched. A decision that is not yet sealed holds the defaults and they mean nothing until it is.
SET lock_timeout = '5s';

ALTER TABLE decision_record
  ADD COLUMN seal_version int NOT NULL DEFAULT 1,
  ADD COLUMN tsa_profile text NOT NULL DEFAULT 'platform';

ALTER TABLE submission_record
  ADD COLUMN seal_version int NOT NULL DEFAULT 1,
  ADD COLUMN tsa_profile text NOT NULL DEFAULT 'platform';

-- A PDF seal has no format version of its own: the artifact keeps the key version it already holds and the profile.
ALTER TABLE artifact
  ADD COLUMN tsa_profile text NOT NULL DEFAULT 'platform';
