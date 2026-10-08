package sqlingest

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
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

func TestValueMeaning(t *testing.T) {
	notes := []string{"Order status code. Values: 1=new, 2=shipped, 9=cancelled; 19 is unused.", "'Fast moving' = sells quickly"}
	for value, want := range map[string]string{
		"9":           "9=cancelled",
		"19":          "19 is unused.",
		"2":           "2=shipped",
		"fast moving": "'Fast moving' = sells quickly",
		"3":           "",
		"new":         "Values: 1=new",
	} {
		if got := valueMeaning(value, notes); got != want {
			t.Errorf("valueMeaning(%q) = %q, want %q", value, got, want)
		}
	}
	if got := valueMeaning("4", []string{"values: 2, 4, 6"}); got != "" {
		t.Errorf("bare value in a list got meaning %q", got)
	}
}

// Needs a source DB with at least 2 tables in schema public: SOURCE_DATABASE_URL set, else skipped.
// DB-agnostic: uses whatever tables introspection finds.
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
	if len(infos) < 2 {
		t.Fatalf("need at least 2 tables in public, got %d", len(infos))
	}
	scope := map[string]store.TableInfo{}
	for _, in := range infos {
		scope[in.Name()] = in
		if len(in.Samples.Rows) > sampleRows {
			t.Errorf("%s: %d sample rows, want at most %d", in.Name(), len(in.Samples.Rows), sampleRows)
		}
	}
	tbl := pgx.Identifier{infos[0].Schema, infos[0].Table}.Sanitize()
	excluded := infos[1]
	delete(scope, excluded.Name())
	if _, err := lookup(scope, excluded.Name()); err == nil {
		t.Error("lookup accepted an excluded table")
	}

	if _, err := runReadOnly(ctx, src, scope, "SELECT 1 FROM "+tbl+";"); err != nil {
		t.Errorf("good query: %v", err)
	}
	rows, err := runReadOnly(ctx, src, scope, "SELECT g, g * 2 AS d FROM generate_series(1, 30) g")
	if err != nil || len(rows.Rows) != maxRows || !rows.Truncated || len(rows.Columns) != 2 {
		t.Errorf("truncation: %+v, %v", rows, err)
	}
	if _, err := runReadOnly(ctx, src, scope, "SELECT nope FROM "+tbl); err == nil || !strings.Contains(err.Error(), "at character 8") {
		t.Errorf("bad column: want error at character 8, got %v", err)
	}
	ex := pgx.Identifier{excluded.Schema, excluded.Table}.Sanitize()
	if _, err := runReadOnly(ctx, src, scope, "SELECT count(*) FROM "+ex); err == nil || !strings.Contains(err.Error(), "excluded") {
		t.Errorf("excluded table: got %v", err)
	}
	for _, write := range []string{
		"WITH d AS (DELETE FROM " + tbl + " RETURNING 1) SELECT * FROM d",
		"SELECT 1; DELETE FROM " + tbl,
	} {
		if _, err := runReadOnly(ctx, src, scope, write); err == nil {
			t.Errorf("write accepted: %q", write)
		}
	}
}
