-- 000002_post_bid_condition: reverses the up migration. PostgreSQL drops no enum value, so the type is rebuilt
-- without it; the table's kind checks are dropped and added back around the swap. A condition item left in the
-- register fails the cast and stops the rollback.
SET lock_timeout = '5s';

ALTER TABLE post_bid_item
  DROP CONSTRAINT post_bid_item_check,
  DROP CONSTRAINT post_bid_item_check1,
  DROP CONSTRAINT post_bid_item_check2;
ALTER TYPE post_bid_kind RENAME TO post_bid_kind_with_condition;
CREATE TYPE post_bid_kind AS ENUM ('grading', 'query', 'answer', 'meeting', 'concession');
ALTER TABLE post_bid_item ALTER COLUMN kind TYPE post_bid_kind USING kind::text::post_bid_kind;
DROP TYPE post_bid_kind_with_condition;
ALTER TABLE post_bid_item
  ADD CHECK (kind <> 'answer' OR parent_item_id IS NOT NULL),
  ADD CHECK (kind <> 'concession' OR submission_id IS NOT NULL),
  ADD CHECK ((kind = 'meeting') = (occurred_on IS NOT NULL));
