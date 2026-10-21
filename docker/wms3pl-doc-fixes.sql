-- Doc fixes for wms3pl (vectors_wms only): short leads prepended to table/column descriptions, so they
-- survive the 50-char cut in the card and describe_table. Idempotent: a description that already starts
-- with its lead is left alone. Run, then POST /review/load-approved to re-embed.
--   docker exec -i ingestion-adk-pgvector-1 psql -U postgres -d vectors_wms -v ON_ERROR_STOP=1 < docker/wms3pl-doc-fixes.sql
DO $$ BEGIN IF current_database() <> 'vectors_wms' THEN RAISE EXCEPTION 'wrong db: %', current_database(); END IF; END $$;

BEGIN;

-- col NULL = table description. replace = the lead becomes the whole description.
CREATE TEMP TABLE fix (tbl text, col text, lead text, replace bool NOT NULL DEFAULT false) ON COMMIT DROP;
INSERT INTO fix (tbl, col, lead) VALUES
  ('public.sku_master', NULL, 'All SKUs + variants; bridge to product_master.'),
  ('public.product_master', NULL, 'Products; reach from sku_code via sku_master.'),
  ('public.company_master', NULL, 'Clients (3PL tenants); ''client'' = company.'),
  ('public.customer_master', NULL, 'End buyers of clients; never ''client''.'),
  ('public.product_master', 'sku_code', 'Primary SKU only; other SKUs via sku_master.'),
  ('public.sku_master', 'product_id', 'Bridge: any sku_code -> product_master here.'),
  ('public.sales_order', 'company_id', 'Client (3PL tenant) id; ''by client'' = this.'),
  ('public.returns', 'company_id', 'Client (3PL tenant) id; ''by client'' = this.'),
  ('public.inventory_master', 'company_id', 'Client (3PL tenant) id; ''by client'' = this.'),
  ('public.company_warehouse_config', 'storage_type', 'Label only; filter dedicated_storage instead.'),
  ('public.company_master', 'client_priority', '''High priority'' = ''gold'' only.'),
  ('public.delivery', 'actual_delivery_date', 'Real delivery date; use for lead time/lateness.'),
  ('public.sales_order', 'expected_delivery_date', 'Promise; actual: delivery.actual_delivery_date'),
  ('public.shipment', 'carrier_name', 'Carrier; ''by carrier'' groups on this.'),
  ('public.shipment', 'service_type', 'Service tier, not the carrier.'),
  ('public.product_master', 'cartons_per_pallet', 'Units/pallet=units_per_box*boxes_per_carton*this'),
  ('public.sku_master', 'case_quantity', 'Units per case; not for units/pallet.');
INSERT INTO fix VALUES
  ('public.company_warehouse_config', 'dedicated_storage', 'Use for ''dedicated storage'' (true = dedicated).', true);

DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM fix WHERE length(lead) > 48) THEN RAISE EXCEPTION 'lead over 48 chars'; END IF;
  IF EXISTS (SELECT 1 FROM fix f WHERE NOT EXISTS (SELECT 1 FROM rag.tables t WHERE t.name = f.tbl AND t.doc IS NOT NULL
      AND (f.col IS NULL OR EXISTS (SELECT 1 FROM jsonb_array_elements(t.doc->'columns') e WHERE e->>'name' = f.col))))
  THEN RAISE EXCEPTION 'fix target missing'; END IF;
END $$;

-- One UPDATE per table rebuilding the columns array (UPDATE ... FROM applies only one match per row).
UPDATE rag.tables t SET doc = jsonb_set(t.doc, '{columns}', (
  SELECT jsonb_agg(CASE
      WHEN f.lead IS NULL OR starts_with(e->>'description', f.lead) THEN e
      WHEN f.replace THEN jsonb_set(e, '{description}', to_jsonb(f.lead))
      ELSE jsonb_set(e, '{description}', to_jsonb(f.lead || ' ' || (e->>'description'))) END ORDER BY o)
  FROM jsonb_array_elements(t.doc->'columns') WITH ORDINALITY a(e, o)
  LEFT JOIN fix f ON f.tbl = t.name AND f.col = e->>'name'))
WHERE t.name IN (SELECT tbl FROM fix WHERE col IS NOT NULL);

UPDATE rag.tables t SET doc = jsonb_set(t.doc, '{description}', to_jsonb(f.lead || ' ' || (t.doc->>'description')))
FROM fix f
WHERE f.col IS NULL AND f.tbl = t.name AND NOT starts_with(t.doc->>'description', f.lead);

COMMIT;
