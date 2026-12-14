-- 000004_bid_cost_categories: reverses the up migration. A category row, a Tender that holds a bid cost currency
-- with no amount, or an outcome record that holds a bid cost currency stops the rollback before any change, because
-- the previous schema has no place for them. Row security is off so the checks see every tenant's rows; a role that
-- cannot bypass the policies then fails here instead of seeing no rows.
SET lock_timeout = '5s';
SET row_security = off;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM bid_cost_item) THEN
    RAISE EXCEPTION 'bid_cost_item holds categories; the rollback would lose them';
  END IF;
  IF EXISTS (SELECT 1 FROM tender WHERE bid_cost_amount IS NULL AND bid_cost_currency IS NOT NULL) THEN
    RAISE EXCEPTION 'a Tender holds a bid cost currency with no amount; the previous schema refuses it';
  END IF;
  IF EXISTS (SELECT 1 FROM tender_outcome WHERE bid_cost_currency IS NOT NULL) THEN
    RAISE EXCEPTION 'an outcome record holds a bid cost currency; the rollback would lose it';
  END IF;
END $$;

ALTER TABLE tender DROP CONSTRAINT tender_bid_cost_currency_check;
ALTER TABLE tender ADD CHECK ((bid_cost_amount IS NULL) = (bid_cost_currency IS NULL));
ALTER TABLE tender_outcome DROP COLUMN bid_cost_currency;
DROP TABLE bid_cost_item;
DROP TYPE bid_cost_category;
RESET row_security;
