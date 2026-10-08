// Package sqlingest turns a source Postgres DB into text-to-SQL knowledge: introspection, agent tools, and (later) docs and Q→SQL pairs.
package sqlingest

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"ingestion-adk/internal/store"
)

const (
	maxLowCard = 50 // a column with at most this many distinct values gets all of them listed
	sampleRows = 5
)

// Introspect reads every ordinary table in schema: columns, keys, comments, sample rows and the
// distinct values of low-cardinality columns. It fails if any table has never been analyzed.
// ponytail: plain tables only (no views/partitions); add relkinds when a source needs them.
func Introspect(ctx context.Context, src *pgxpool.Pool, schema string) ([]store.TableInfo, error) {
	var out []store.TableInfo
	err := pgx.BeginTxFunc(ctx, src, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT c.oid, c.relname, coalesce(obj_description(c.oid, 'pg_class'), ''), c.reltuples::bigint
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relkind = 'r' AND NOT c.relispartition
			ORDER BY c.relname`, schema)
		if err != nil {
			return err
		}
		type rel struct {
			OID  uint32
			Name string
			Comm string
			Rows int64
		}
		rels, err := pgx.CollectRows(rows, pgx.RowToStructByPos[rel])
		if err != nil {
			return err
		}
		if len(rels) == 0 {
			return fmt.Errorf("no tables found in schema %q", schema)
		}
		var unanalyzed []string
		for _, r := range rels {
			if r.Rows < 0 {
				unanalyzed = append(unanalyzed, schema+"."+r.Name)
			}
		}
		if len(unanalyzed) > 0 {
			return fmt.Errorf("no planner statistics for %s: run ANALYZE on the source DB (as the table owner) and retry",
				strings.Join(unanalyzed, ", "))
		}
		for _, r := range rels {
			info, err := introspectTable(ctx, tx, r.OID, store.TableInfo{Schema: schema, Table: r.Name, Comment: r.Comm, RowEstimate: r.Rows})
			if err != nil {
				return fmt.Errorf("introspect %s.%s: %w", schema, r.Name, err)
			}
			out = append(out, info)
		}
		return nil
	})
	return out, err
}

func introspectTable(ctx context.Context, tx pgx.Tx, oid uint32, info store.TableInfo) (store.TableInfo, error) {
	rows, err := tx.Query(ctx, `SELECT a.attname, format_type(a.atttypid, a.atttypmod), NOT a.attnotnull,
			coalesce(pg_get_expr(d.adbin, d.adrelid), ''), coalesce(col_description(a.attrelid, a.attnum), ''),
			s.n_distinct::float8
		FROM pg_attribute a
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		LEFT JOIN pg_stats s ON s.schemaname = $2 AND s.tablename = $3 AND s.attname = a.attname AND NOT s.inherited
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, oid, info.Schema, info.Table)
	if err != nil {
		return info, err
	}
	var nDistinct []*float64
	info.Columns, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (store.Column, error) {
		var c store.Column
		var nd *float64
		err := r.Scan(&c.Name, &c.Type, &c.Nullable, &c.Default, &c.Comment, &nd)
		nDistinct = append(nDistinct, nd)
		return c, err
	})
	if err != nil {
		return info, err
	}

	tbl := pgx.Identifier{info.Schema, info.Table}.Sanitize()
	for i := range info.Columns {
		nd := nDistinct[i]
		if nd == nil {
			continue
		}
		est := *nd // pg_stats: >0 is a count, <0 is minus the fraction of rows
		if est < 0 {
			est = -est * float64(info.RowEstimate)
		}
		if est < 1 || est > maxLowCard {
			continue
		}
		vals, err := topValues(ctx, tx, tbl, info.Columns[i].Name, maxLowCard+1)
		if err != nil {
			return info, err
		}
		if len(vals) <= maxLowCard { // stats can underestimate; keep only truly low-card columns
			info.Columns[i].Values = vals
		}
	}

	rows, err = tx.Query(ctx, `SELECT con.contype::text,
			ARRAY(SELECT a.attname FROM unnest(con.conkey) WITH ORDINALITY k(n, i)
				JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.n ORDER BY k.i)::text[],
			coalesce(rn.nspname || '.' || rc.relname, ''),
			ARRAY(SELECT a.attname FROM unnest(con.confkey) WITH ORDINALITY k(n, i)
				JOIN pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.n ORDER BY k.i)::text[]
		FROM pg_constraint con
		LEFT JOIN pg_class rc ON rc.oid = con.confrelid
		LEFT JOIN pg_namespace rn ON rn.oid = rc.relnamespace
		WHERE con.conrelid = $1 AND con.contype IN ('p', 'f')
		ORDER BY con.conname`, oid)
	if err != nil {
		return info, err
	}
	type constraint struct {
		Kind string
		store.ForeignKey
	}
	cons, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (constraint, error) {
		var c constraint
		err := r.Scan(&c.Kind, &c.Columns, &c.RefTable, &c.RefColumns)
		return c, err
	})
	if err != nil {
		return info, err
	}
	for _, c := range cons {
		if c.Kind == "p" {
			info.PrimaryKey = c.Columns
		} else {
			info.ForeignKeys = append(info.ForeignKeys, c.ForeignKey)
		}
	}

	rows, err = tx.Query(ctx, fmt.Sprintf("SELECT * FROM %s LIMIT %d", tbl, sampleRows), pgx.QueryResultFormats{pgx.TextFormatCode})
	if err != nil {
		return info, err
	}
	info.Samples, err = collect(rows, sampleRows)
	return info, err
}

// topValues returns the most frequent non-null values of col (as text) with their counts.
func topValues(ctx context.Context, tx pgx.Tx, tbl, col string, limit int) ([]store.Value, error) {
	c := pgx.Identifier{col}.Sanitize()
	rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT %[1]s::text, count(*) FROM %[2]s WHERE %[1]s IS NOT NULL
		GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT %[3]d`, c, tbl, limit))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[store.Value])
}

// collect reads up to max rows of a text-format result (see pgx.QueryResultFormats).
func collect(rows pgx.Rows, max int) (store.Rows, error) {
	defer rows.Close()
	out := store.Rows{Columns: []string{}, Rows: [][]*string{}}
	for rows.Next() {
		if len(out.Rows) == max {
			out.Truncated = true
			break
		}
		raw := rows.RawValues()
		row := make([]*string, len(raw))
		for i, b := range raw {
			if b != nil {
				s := string(b)
				row[i] = &s
			}
		}
		out.Rows = append(out.Rows, row)
	}
	for _, f := range rows.FieldDescriptions() {
		out.Columns = append(out.Columns, f.Name)
	}
	return out, rows.Err()
}
