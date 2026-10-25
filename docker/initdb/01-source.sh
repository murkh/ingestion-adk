#!/bin/sh
# Creates the demo `source` DB, seeds it, and adds a read-only role for the pipeline.
set -e
psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres -c "CREATE DATABASE source"
psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d source -f /docker-entrypoint-initdb.d/seed/source-seed.sql
psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d source <<'SQL'
CREATE ROLE source_ro LOGIN PASSWORD 'source_ro';
GRANT CONNECT ON DATABASE source TO source_ro;
GRANT USAGE ON SCHEMA public TO source_ro;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO source_ro;
ALTER ROLE source_ro SET default_transaction_read_only = on;
ANALYZE;
SQL
