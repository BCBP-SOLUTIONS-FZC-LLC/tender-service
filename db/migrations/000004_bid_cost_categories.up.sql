-- 000004_bid_cost_categories: the bid cost of a Tender by category, and the currency the outcome record copies with the
-- bid cost amount (LLD §7.6.12 rule 8, putBidCost). Expand-only: an image of the previous version reads and writes the
-- Tender's three bid cost columns as before and never touches the new table or column. The old rule that the amount
-- and the currency are both set or both null is relaxed to "an amount has a currency", because a Tender holds its
-- currency before it holds a category.
SET lock_timeout = '5s';

CREATE TYPE bid_cost_category AS ENUM ('staff_time', 'consultants', 'printing_courier', 'bonds');

CREATE TABLE bid_cost_item (
  tenant_id uuid NOT NULL,
  tender_id uuid NOT NULL,
  category bid_cost_category NOT NULL,
  amount numeric(18,2) NOT NULL,
  record_version bigint NOT NULL DEFAULT 1,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, tender_id, category),
  CHECK (amount >= 0)
);
ALTER TABLE bid_cost_item ADD FOREIGN KEY (tender_id) REFERENCES tender(id) ON DELETE RESTRICT;
ALTER TABLE bid_cost_item ENABLE ROW LEVEL SECURITY; ALTER TABLE bid_cost_item FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON bid_cost_item USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid) WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE TRIGGER bid_cost_item_touch BEFORE UPDATE ON bid_cost_item FOR EACH ROW WHEN (OLD.* IS DISTINCT FROM NEW.*) EXECUTE FUNCTION touch();
GRANT SELECT, INSERT, UPDATE, DELETE ON bid_cost_item TO tender_purge, tender_app, tender_loop;
GRANT SELECT ON bid_cost_item TO tender_system;

ALTER TABLE tender_outcome ADD COLUMN bid_cost_currency char(3);

-- The old rule's constraint has a generated name, so it is found by its definition; finding none stops the migration,
-- because the old rule would otherwise stay and refuse a currency set before any category.
DO $$
DECLARE c text; dropped int := 0;
BEGIN
  FOR c IN SELECT conname FROM pg_constraint
           WHERE conrelid = 'tender'::regclass AND contype = 'c'
             AND pg_get_constraintdef(oid) = 'CHECK (((bid_cost_amount IS NULL) = (bid_cost_currency IS NULL)))'
  LOOP
    EXECUTE format('ALTER TABLE tender DROP CONSTRAINT %I', c);
    dropped := dropped + 1;
  END LOOP;
  IF dropped = 0 THEN
    RAISE EXCEPTION 'the bid cost currency rule of tender was not found';
  END IF;
END $$;
ALTER TABLE tender ADD CONSTRAINT tender_bid_cost_currency_check CHECK (bid_cost_amount IS NULL OR bid_cost_currency IS NOT NULL);
