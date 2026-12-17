-- 000008_bid_cost_category_keys: a bid cost category becomes a text key, so a tenant can add categories of its own, and
-- the tenant settings hold the tenant's list (LLD §2.18.7 item 4, §3.8). The seven standard keys and the tenant's keys
-- are checked by the service, which reads the tenant's list under the Tender lock; the database holds the form of the key.
-- An image of the previous version, which sends the category as the enum, is not run against this schema: the
-- migration job runs before the new image, as every migration of this service does.
SET lock_timeout = '5s';

ALTER TABLE bid_cost_item ALTER COLUMN category TYPE text USING category::text;
ALTER TABLE bid_cost_item ADD CONSTRAINT bid_cost_item_category_check CHECK (category ~ '^[a-z][a-z0-9_]{0,63}$');
DROP TYPE bid_cost_category;

ALTER TABLE tenant_settings ADD COLUMN bid_cost_categories jsonb NOT NULL DEFAULT '[]';
