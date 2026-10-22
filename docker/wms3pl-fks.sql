-- Foreign keys for wms3pl (source DB): the pg_dump restore has PKs but no FKs. Every *_id column below
-- matched its target PK with 0 orphan rows (checked 2026-10-22), so the constraints are validated.
-- Skipped: double precision *_id/asn_no columns (all NULL) and *_code/*_no columns (targets not unique).
-- Idempotent. Run as postgres (source_ro is read-only), then re-introspect schema public on /review/tables.
-- The restore is manual: re-run after any re-restore.
--   docker exec -i ingestion-adk-pgvector-1 psql -U postgres -d wms3pl -v ON_ERROR_STOP=1 < docker/wms3pl-fks.sql
DO $$ BEGIN IF current_database() <> 'wms3pl' THEN RAISE EXCEPTION 'wrong db: %', current_database(); END IF; END $$;

BEGIN;

ALTER TABLE public.asn DROP CONSTRAINT IF EXISTS fk_asn_purchase_order_id, ADD CONSTRAINT fk_asn_purchase_order_id FOREIGN KEY (purchase_order_id) REFERENCES public.purchase_order (purchase_order_id);
ALTER TABLE public.asn DROP CONSTRAINT IF EXISTS fk_asn_vendor_id, ADD CONSTRAINT fk_asn_vendor_id FOREIGN KEY (vendor_id) REFERENCES public.vendor_master (vendor_id);
ALTER TABLE public.asn DROP CONSTRAINT IF EXISTS fk_asn_company_id, ADD CONSTRAINT fk_asn_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.asn DROP CONSTRAINT IF EXISTS fk_asn_warehouse_id, ADD CONSTRAINT fk_asn_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.asn DROP CONSTRAINT IF EXISTS fk_asn_carrier_id, ADD CONSTRAINT fk_asn_carrier_id FOREIGN KEY (carrier_id) REFERENCES public.carrier_master (carrier_id);
ALTER TABLE public.carrier_master DROP CONSTRAINT IF EXISTS fk_carrier_master_company_id, ADD CONSTRAINT fk_carrier_master_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.company_warehouse_config DROP CONSTRAINT IF EXISTS fk_company_warehouse_config_company_id, ADD CONSTRAINT fk_company_warehouse_config_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.company_warehouse_config DROP CONSTRAINT IF EXISTS fk_company_warehouse_config_warehouse_id, ADD CONSTRAINT fk_company_warehouse_config_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.customer_master DROP CONSTRAINT IF EXISTS fk_customer_master_company_id, ADD CONSTRAINT fk_customer_master_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.delivery DROP CONSTRAINT IF EXISTS fk_delivery_shipment_id, ADD CONSTRAINT fk_delivery_shipment_id FOREIGN KEY (shipment_id) REFERENCES public.shipment (shipment_id);
ALTER TABLE public.delivery DROP CONSTRAINT IF EXISTS fk_delivery_sales_order_id, ADD CONSTRAINT fk_delivery_sales_order_id FOREIGN KEY (sales_order_id) REFERENCES public.sales_order (sales_order_id);
ALTER TABLE public.delivery DROP CONSTRAINT IF EXISTS fk_delivery_customer_id, ADD CONSTRAINT fk_delivery_customer_id FOREIGN KEY (customer_id) REFERENCES public.customer_master (customer_id);
ALTER TABLE public.delivery DROP CONSTRAINT IF EXISTS fk_delivery_carrier_id, ADD CONSTRAINT fk_delivery_carrier_id FOREIGN KEY (carrier_id) REFERENCES public.carrier_master (carrier_id);
ALTER TABLE public.grn DROP CONSTRAINT IF EXISTS fk_grn_purchase_order_id, ADD CONSTRAINT fk_grn_purchase_order_id FOREIGN KEY (purchase_order_id) REFERENCES public.purchase_order (purchase_order_id);
ALTER TABLE public.grn DROP CONSTRAINT IF EXISTS fk_grn_asn_id, ADD CONSTRAINT fk_grn_asn_id FOREIGN KEY (asn_id) REFERENCES public.asn (asn_id);
ALTER TABLE public.grn DROP CONSTRAINT IF EXISTS fk_grn_vendor_id, ADD CONSTRAINT fk_grn_vendor_id FOREIGN KEY (vendor_id) REFERENCES public.vendor_master (vendor_id);
ALTER TABLE public.grn DROP CONSTRAINT IF EXISTS fk_grn_company_id, ADD CONSTRAINT fk_grn_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.grn DROP CONSTRAINT IF EXISTS fk_grn_warehouse_id, ADD CONSTRAINT fk_grn_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.grn DROP CONSTRAINT IF EXISTS fk_grn_inventory_transaction_id, ADD CONSTRAINT fk_grn_inventory_transaction_id FOREIGN KEY (inventory_transaction_id) REFERENCES public.inventory_transaction (transaction_id);
ALTER TABLE public.inventory_master DROP CONSTRAINT IF EXISTS fk_inventory_master_sku_id, ADD CONSTRAINT fk_inventory_master_sku_id FOREIGN KEY (sku_id) REFERENCES public.sku_master (sku_id);
ALTER TABLE public.inventory_master DROP CONSTRAINT IF EXISTS fk_inventory_master_company_id, ADD CONSTRAINT fk_inventory_master_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.inventory_master DROP CONSTRAINT IF EXISTS fk_inventory_master_warehouse_id, ADD CONSTRAINT fk_inventory_master_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.inventory_master DROP CONSTRAINT IF EXISTS fk_inventory_master_location_id, ADD CONSTRAINT fk_inventory_master_location_id FOREIGN KEY (location_id) REFERENCES public.location_master (location_id);
ALTER TABLE public.inventory_transaction DROP CONSTRAINT IF EXISTS fk_inventory_transaction_inventory_id, ADD CONSTRAINT fk_inventory_transaction_inventory_id FOREIGN KEY (inventory_id) REFERENCES public.inventory_master (inventory_id);
ALTER TABLE public.inventory_transaction DROP CONSTRAINT IF EXISTS fk_inventory_transaction_sku_id, ADD CONSTRAINT fk_inventory_transaction_sku_id FOREIGN KEY (sku_id) REFERENCES public.sku_master (sku_id);
ALTER TABLE public.inventory_transaction DROP CONSTRAINT IF EXISTS fk_inventory_transaction_company_id, ADD CONSTRAINT fk_inventory_transaction_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.inventory_transaction DROP CONSTRAINT IF EXISTS fk_inventory_transaction_warehouse_id, ADD CONSTRAINT fk_inventory_transaction_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.inventory_transaction DROP CONSTRAINT IF EXISTS fk_inventory_transaction_from_location_id, ADD CONSTRAINT fk_inventory_transaction_from_location_id FOREIGN KEY (from_location_id) REFERENCES public.location_master (location_id);
ALTER TABLE public.inventory_transaction DROP CONSTRAINT IF EXISTS fk_inventory_transaction_to_location_id, ADD CONSTRAINT fk_inventory_transaction_to_location_id FOREIGN KEY (to_location_id) REFERENCES public.location_master (location_id);
ALTER TABLE public.location_master DROP CONSTRAINT IF EXISTS fk_location_master_warehouse_id, ADD CONSTRAINT fk_location_master_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.packing DROP CONSTRAINT IF EXISTS fk_packing_pick_list_id, ADD CONSTRAINT fk_packing_pick_list_id FOREIGN KEY (pick_list_id) REFERENCES public.pick_list (pick_list_id);
ALTER TABLE public.packing DROP CONSTRAINT IF EXISTS fk_packing_sales_order_id, ADD CONSTRAINT fk_packing_sales_order_id FOREIGN KEY (sales_order_id) REFERENCES public.sales_order (sales_order_id);
ALTER TABLE public.packing DROP CONSTRAINT IF EXISTS fk_packing_warehouse_id, ADD CONSTRAINT fk_packing_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.pick_list DROP CONSTRAINT IF EXISTS fk_pick_list_sales_order_id, ADD CONSTRAINT fk_pick_list_sales_order_id FOREIGN KEY (sales_order_id) REFERENCES public.sales_order (sales_order_id);
ALTER TABLE public.pick_list DROP CONSTRAINT IF EXISTS fk_pick_list_warehouse_id, ADD CONSTRAINT fk_pick_list_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.product_master DROP CONSTRAINT IF EXISTS fk_product_master_company_id, ADD CONSTRAINT fk_product_master_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.product_warehouse_config DROP CONSTRAINT IF EXISTS fk_product_warehouse_config_sku_id, ADD CONSTRAINT fk_product_warehouse_config_sku_id FOREIGN KEY (sku_id) REFERENCES public.sku_master (sku_id);
ALTER TABLE public.product_warehouse_config DROP CONSTRAINT IF EXISTS fk_product_warehouse_config_company_id, ADD CONSTRAINT fk_product_warehouse_config_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.product_warehouse_config DROP CONSTRAINT IF EXISTS fk_product_warehouse_config_warehouse_id, ADD CONSTRAINT fk_product_warehouse_config_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.purchase_order DROP CONSTRAINT IF EXISTS fk_purchase_order_vendor_id, ADD CONSTRAINT fk_purchase_order_vendor_id FOREIGN KEY (vendor_id) REFERENCES public.vendor_master (vendor_id);
ALTER TABLE public.purchase_order DROP CONSTRAINT IF EXISTS fk_purchase_order_company_id, ADD CONSTRAINT fk_purchase_order_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.purchase_order DROP CONSTRAINT IF EXISTS fk_purchase_order_warehouse_id, ADD CONSTRAINT fk_purchase_order_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.purchase_order_line DROP CONSTRAINT IF EXISTS fk_purchase_order_line_purchase_order_id, ADD CONSTRAINT fk_purchase_order_line_purchase_order_id FOREIGN KEY (purchase_order_id) REFERENCES public.purchase_order (purchase_order_id);
ALTER TABLE public.purchase_order_line DROP CONSTRAINT IF EXISTS fk_purchase_order_line_sku_id, ADD CONSTRAINT fk_purchase_order_line_sku_id FOREIGN KEY (sku_id) REFERENCES public.sku_master (sku_id);
ALTER TABLE public.returns DROP CONSTRAINT IF EXISTS fk_returns_sales_order_id, ADD CONSTRAINT fk_returns_sales_order_id FOREIGN KEY (sales_order_id) REFERENCES public.sales_order (sales_order_id);
ALTER TABLE public.returns DROP CONSTRAINT IF EXISTS fk_returns_shipment_id, ADD CONSTRAINT fk_returns_shipment_id FOREIGN KEY (shipment_id) REFERENCES public.shipment (shipment_id);
ALTER TABLE public.returns DROP CONSTRAINT IF EXISTS fk_returns_delivery_id, ADD CONSTRAINT fk_returns_delivery_id FOREIGN KEY (delivery_id) REFERENCES public.delivery (delivery_id);
ALTER TABLE public.returns DROP CONSTRAINT IF EXISTS fk_returns_customer_id, ADD CONSTRAINT fk_returns_customer_id FOREIGN KEY (customer_id) REFERENCES public.customer_master (customer_id);
ALTER TABLE public.returns DROP CONSTRAINT IF EXISTS fk_returns_company_id, ADD CONSTRAINT fk_returns_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.returns DROP CONSTRAINT IF EXISTS fk_returns_sku_id, ADD CONSTRAINT fk_returns_sku_id FOREIGN KEY (sku_id) REFERENCES public.sku_master (sku_id);
ALTER TABLE public.returns DROP CONSTRAINT IF EXISTS fk_returns_warehouse_id, ADD CONSTRAINT fk_returns_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.returns DROP CONSTRAINT IF EXISTS fk_returns_inventory_transaction_id, ADD CONSTRAINT fk_returns_inventory_transaction_id FOREIGN KEY (inventory_transaction_id) REFERENCES public.inventory_transaction (transaction_id);
ALTER TABLE public.sales_order DROP CONSTRAINT IF EXISTS fk_sales_order_company_id, ADD CONSTRAINT fk_sales_order_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.sales_order DROP CONSTRAINT IF EXISTS fk_sales_order_customer_id, ADD CONSTRAINT fk_sales_order_customer_id FOREIGN KEY (customer_id) REFERENCES public.customer_master (customer_id);
ALTER TABLE public.sales_order DROP CONSTRAINT IF EXISTS fk_sales_order_warehouse_id, ADD CONSTRAINT fk_sales_order_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.sales_order DROP CONSTRAINT IF EXISTS fk_sales_order_carrier_id, ADD CONSTRAINT fk_sales_order_carrier_id FOREIGN KEY (carrier_id) REFERENCES public.carrier_master (carrier_id);
ALTER TABLE public.sales_order_line DROP CONSTRAINT IF EXISTS fk_sales_order_line_sales_order_id, ADD CONSTRAINT fk_sales_order_line_sales_order_id FOREIGN KEY (sales_order_id) REFERENCES public.sales_order (sales_order_id);
ALTER TABLE public.sales_order_line DROP CONSTRAINT IF EXISTS fk_sales_order_line_sku_id, ADD CONSTRAINT fk_sales_order_line_sku_id FOREIGN KEY (sku_id) REFERENCES public.sku_master (sku_id);
ALTER TABLE public.shipment DROP CONSTRAINT IF EXISTS fk_shipment_sales_order_id, ADD CONSTRAINT fk_shipment_sales_order_id FOREIGN KEY (sales_order_id) REFERENCES public.sales_order (sales_order_id);
ALTER TABLE public.shipment DROP CONSTRAINT IF EXISTS fk_shipment_packing_id, ADD CONSTRAINT fk_shipment_packing_id FOREIGN KEY (packing_id) REFERENCES public.packing (packing_id);
ALTER TABLE public.shipment DROP CONSTRAINT IF EXISTS fk_shipment_pick_list_id, ADD CONSTRAINT fk_shipment_pick_list_id FOREIGN KEY (pick_list_id) REFERENCES public.pick_list (pick_list_id);
ALTER TABLE public.shipment DROP CONSTRAINT IF EXISTS fk_shipment_warehouse_id, ADD CONSTRAINT fk_shipment_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.shipment DROP CONSTRAINT IF EXISTS fk_shipment_carrier_id, ADD CONSTRAINT fk_shipment_carrier_id FOREIGN KEY (carrier_id) REFERENCES public.carrier_master (carrier_id);
ALTER TABLE public.shipment DROP CONSTRAINT IF EXISTS fk_shipment_inventory_transaction_id, ADD CONSTRAINT fk_shipment_inventory_transaction_id FOREIGN KEY (inventory_transaction_id) REFERENCES public.inventory_transaction (transaction_id);
ALTER TABLE public.sku_master DROP CONSTRAINT IF EXISTS fk_sku_master_product_id, ADD CONSTRAINT fk_sku_master_product_id FOREIGN KEY (product_id) REFERENCES public.product_master (product_id);
ALTER TABLE public.stock_adjustment DROP CONSTRAINT IF EXISTS fk_stock_adjustment_inventory_id, ADD CONSTRAINT fk_stock_adjustment_inventory_id FOREIGN KEY (inventory_id) REFERENCES public.inventory_master (inventory_id);
ALTER TABLE public.stock_adjustment DROP CONSTRAINT IF EXISTS fk_stock_adjustment_inventory_transaction_id, ADD CONSTRAINT fk_stock_adjustment_inventory_transaction_id FOREIGN KEY (inventory_transaction_id) REFERENCES public.inventory_transaction (transaction_id);
ALTER TABLE public.stock_adjustment DROP CONSTRAINT IF EXISTS fk_stock_adjustment_sku_id, ADD CONSTRAINT fk_stock_adjustment_sku_id FOREIGN KEY (sku_id) REFERENCES public.sku_master (sku_id);
ALTER TABLE public.stock_adjustment DROP CONSTRAINT IF EXISTS fk_stock_adjustment_company_id, ADD CONSTRAINT fk_stock_adjustment_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.stock_adjustment DROP CONSTRAINT IF EXISTS fk_stock_adjustment_warehouse_id, ADD CONSTRAINT fk_stock_adjustment_warehouse_id FOREIGN KEY (warehouse_id) REFERENCES public.warehouse_master (warehouse_id);
ALTER TABLE public.stock_adjustment DROP CONSTRAINT IF EXISTS fk_stock_adjustment_location_id, ADD CONSTRAINT fk_stock_adjustment_location_id FOREIGN KEY (location_id) REFERENCES public.location_master (location_id);
ALTER TABLE public.vendor_master DROP CONSTRAINT IF EXISTS fk_vendor_master_company_id, ADD CONSTRAINT fk_vendor_master_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);
ALTER TABLE public.warehouse_master DROP CONSTRAINT IF EXISTS fk_warehouse_master_company_id, ADD CONSTRAINT fk_warehouse_master_company_id FOREIGN KEY (company_id) REFERENCES public.company_master (company_id);

COMMIT;
