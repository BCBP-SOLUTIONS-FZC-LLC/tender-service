-- 000002_post_bid_condition: the post-bid kind of the condition a favourable conditional award opens (LLD §2.13.6
-- item 10). Expand-only: an image of the previous version never writes the new value.
SET lock_timeout = '5s';

ALTER TYPE post_bid_kind ADD VALUE IF NOT EXISTS 'condition';
