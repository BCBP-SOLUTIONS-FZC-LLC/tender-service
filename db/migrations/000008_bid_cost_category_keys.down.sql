-- 000008_bid_cost_category_keys: reverses the up migration. A category row whose key is not one of the four the enum
-- held, or a tenant that holds categories of its own, stops the rollback before any change, because the previous schema
-- has no place for them. Row security is off so the checks see every tenant's rows; a role that cannot bypass the
-- policies then fails here instead of seeing no rows.
SET lock_timeout = '5s';
SET row_security = off;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM bid_cost_item WHERE category NOT IN ('staff_time', 'consultants', 'printing_courier', 'bonds')) THEN
    RAISE EXCEPTION 'bid_cost_item holds a category the previous schema has no place for; the rollback would lose it';
  END IF;
  IF EXISTS (SELECT 1 FROM tenant_settings WHERE bid_cost_categories <> '[]'::jsonb) THEN
    RAISE EXCEPTION 'a tenant holds bid cost categories of its own; the rollback would lose them';
  END IF;
END $$;

ALTER TABLE tenant_settings DROP COLUMN bid_cost_categories;

CREATE TYPE bid_cost_category AS ENUM ('staff_time', 'consultants', 'printing_courier', 'bonds');
ALTER TABLE bid_cost_item DROP CONSTRAINT bid_cost_item_category_check;
ALTER TABLE bid_cost_item ALTER COLUMN category TYPE bid_cost_category USING category::bid_cost_category;
RESET row_security;
