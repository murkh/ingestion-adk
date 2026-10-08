package sqlingest

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"ingestion-adk/internal/store"
)

func TestCheckSelect(t *testing.T) {
	for _, ok := range []string{"select 1", " SELECT\n1 ;", "WITH x AS (SELECT 1) SELECT * FROM x"} {
		if _, err := checkSelect(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "DELETE FROM orders", "insert into t values (1)", "selectx", "VACUUM", "-- c\nDROP TABLE t"} {
		if _, err := checkSelect(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Needs the seeded demo source DB: SOURCE_DATABASE_URL set, else skipped.
func TestSourceDB(t *testing.T) {
	dsn := os.Getenv("SOURCE_DATABASE_URL")
	if dsn == "" {
		t.Skip("SOURCE_DATABASE_URL not set")
	}
	ctx := context.Background()
	src, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	infos, err := Introspect(ctx, src, "public")
	if err != nil {
		t.Fatal(err)
	}
	scope := map[string]store.TableInfo{}
	for _, in := range infos {
		scope[in.Name()] = in
	}
	orders := scope["public.orders"]
	var stat []string
	for _, c := range orders.Columns {
		if c.Name == "stat_cd" {
			for _, v := range c.Values {
				stat = append(stat, v.Value)
			}
		}
	}
	slices.Sort(stat)
	if !slices.Equal(stat, []string{"1", "2", "3", "9"}) {
		t.Errorf("orders.stat_cd values = %v", stat)
	}
	if len(orders.ForeignKeys) != 0 || len(scope["public.order_items"].ForeignKeys) != 2 {
		t.Errorf("FKs: orders %v, order_items %v", orders.ForeignKeys, scope["public.order_items"].ForeignKeys)
	}
	if len(orders.Samples.Rows) != sampleRows {
		t.Errorf("want %d sample rows, got %d", sampleRows, len(orders.Samples.Rows))
	}

	delete(scope, "public.stg_orders_import") // excluded
	if _, err := lookup(scope, "public.stg_orders_import"); err == nil {
		t.Error("lookup accepted an excluded table")
	}

	rows, err := runReadOnly(ctx, src, scope, "SELECT o.id, c.rgn FROM public.orders o JOIN public.customers c ON c.id = o.cust_id;")
	if err != nil || len(rows.Rows) != maxRows || !rows.Truncated || len(rows.Columns) != 2 {
		t.Errorf("good query: %+v, %v", rows, err)
	}
	if _, err := runReadOnly(ctx, src, scope, "SELECT nope FROM public.orders"); err == nil || !strings.Contains(err.Error(), "at character 8") {
		t.Errorf("bad column: want error at character 8, got %v", err)
	}
	if _, err := runReadOnly(ctx, src, scope, "SELECT count(*) FROM public.stg_orders_import"); err == nil || !strings.Contains(err.Error(), "excluded") {
		t.Errorf("excluded table: got %v", err)
	}
	for _, write := range []string{
		"WITH d AS (DELETE FROM public.orders RETURNING id) SELECT * FROM d",
		"SELECT 1; DELETE FROM public.orders",
	} {
		if _, err := runReadOnly(ctx, src, scope, write); err == nil {
			t.Errorf("write accepted: %q", write)
		}
	}
}
