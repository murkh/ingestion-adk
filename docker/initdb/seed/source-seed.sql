-- Demo source schema with deliberate ambiguities to exercise the human-in-the-loop review:
--   orders.stat_cd   coded status (1,2,3,9) with no lookup table
--   orders.amt       money with no currency/unit stated
--   orders.cust_id   joins customers.id but has NO foreign key
--   customers.rgn    cryptic region code
--   orders.chnl      single-letter channel code
--   stg_orders_import  raw staging table that should be excluded
SELECT setseed(0.42);

CREATE TABLE customers (
  id         serial PRIMARY KEY,
  full_name  text NOT NULL,
  email      text UNIQUE NOT NULL,
  rgn        char(1) NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE customers IS 'Registered customers';

CREATE TABLE products (
  id         serial PRIMARY KEY,
  sku        text UNIQUE NOT NULL,
  name       text NOT NULL,
  category   text NOT NULL,
  unit_price numeric(10,2) NOT NULL
);

CREATE TABLE orders (
  id       serial PRIMARY KEY,
  cust_id  int NOT NULL,             -- intentionally no FK
  order_dt date NOT NULL,
  stat_cd  smallint NOT NULL,
  chnl     char(1) NOT NULL,
  amt      numeric(12,2) NOT NULL
);

CREATE TABLE order_items (
  id         serial PRIMARY KEY,
  order_id   int NOT NULL REFERENCES orders(id),
  product_id int NOT NULL REFERENCES products(id),
  qty        int NOT NULL,
  price      numeric(10,2) NOT NULL
);

CREATE TABLE stg_orders_import (
  raw_line    text,
  loaded_at   timestamptz DEFAULT now(),
  batch_no    text
);

INSERT INTO customers (full_name, email, rgn, created_at)
SELECT 'Customer ' || g, 'customer' || g || '@example.com',
       (ARRAY['N','S','E','W'])[1 + floor(random() * 4)::int],
       now() - (random() * interval '700 days')
FROM generate_series(1, 200) g;

INSERT INTO products (sku, name, category, unit_price)
SELECT 'SKU-' || lpad(g::text, 4, '0'), 'Product ' || g,
       (ARRAY['Electronics','Home','Toys','Books','Garden'])[1 + floor(random() * 5)::int],
       round((5 + random() * 495)::numeric, 2)
FROM generate_series(1, 50) g;

INSERT INTO orders (cust_id, order_dt, stat_cd, chnl, amt)
SELECT 1 + floor(random() * 200)::int,
       current_date - floor(random() * 365)::int,
       (ARRAY[1,2,2,3,3,3,9])[1 + floor(random() * 7)::int],
       (ARRAY['W','A','S'])[1 + floor(random() * 3)::int],
       0
FROM generate_series(1, 1000);

INSERT INTO order_items (order_id, product_id, qty, price)
SELECT o.id, p.id, 1 + floor(random() * 4)::int, p.unit_price
FROM orders o
CROSS JOIN LATERAL (
  SELECT id, unit_price FROM products
  WHERE o.id > 0  -- correlate so each order gets its own random picks
  ORDER BY random() LIMIT 1 + floor(random() * 3)::int
) p;

UPDATE orders o SET amt = s.total
FROM (SELECT order_id, sum(qty * price) AS total FROM order_items GROUP BY order_id) s
WHERE s.order_id = o.id;

INSERT INTO stg_orders_import (raw_line, batch_no)
SELECT 'ORD|' || g || '|RAW', 'B' || (g % 5)
FROM generate_series(1, 100) g;
