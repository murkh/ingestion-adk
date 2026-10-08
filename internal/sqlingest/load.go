package sqlingest

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"

	"ingestion-adk/internal/store"
)

// sqlKinds are the rag.embeddings kinds Load replaces for a table (source = table name).
var sqlKinds = []string{"table", "column", "value", "qa_pair"}

// Load embeds an approved table's knowledge into rag.embeddings and sets status loaded: one table
// record, one per column, one per distinct low-cardinality value and one per approved Q→SQL pair.
// It replaces what an earlier load wrote, so reloading is idempotent.
func Load(ctx context.Context, t *Tools, table string) error {
	tb, err := t.Store.Table(ctx, table)
	if err != nil {
		return err
	}
	if !tb.Included || tb.Doc == nil || (tb.Status != "approved" && tb.Status != "loaded") {
		return fmt.Errorf("%s is not an included table with approved Q→SQL pairs", table)
	}
	gl, err := t.Store.Glossary(ctx, table)
	if err != nil {
		return err
	}
	recs := docRecords(tb, gl)
	for _, p := range tb.QAPairs {
		if !p.Approved {
			continue
		}
		tables, err := t.queryTables(ctx, p.SQL)
		if err != nil {
			return fmt.Errorf("pair %q: %w", p.Question, err)
		}
		recs = append(recs, store.Record{Kind: "qa_pair", Content: p.Question,
			Metadata: map[string]any{"table": table, "sql": p.SQL, "tables": tables}})
	}
	if err := t.Store.ReplaceSource(ctx, table, sqlKinds, recs); err != nil {
		return err
	}
	return t.Store.SetStatus(ctx, table, "loaded")
}

// queryTables returns the sorted relations sql scans.
func (t *Tools) queryTables(ctx context.Context, sql string) ([]string, error) {
	sql, err := checkSelect(sql)
	if err != nil {
		return nil, err
	}
	var rels map[string]bool
	err = readOnly(ctx, t.Src, func(tx pgx.Tx) error {
		rels, err = planRelations(ctx, tx, sql)
		return err
	})
	return slices.Sorted(maps.Keys(rels)), err
}

// docRecords builds the table, column and value records from the introspection and the approved doc.
func docRecords(tb store.Table, gl []store.GlossaryEntry) []store.Record {
	desc := map[string]string{}
	for _, c := range tb.Doc.Columns {
		desc[c.Name] = c.Description
	}
	recs := []store.Record{{Kind: "table", Content: tb.Name + ": " + tb.Doc.Description,
		Metadata: map[string]any{"table": tb.Name}}}
	for _, c := range tb.Info.Columns {
		col := tb.Name + "." + c.Name
		recs = append(recs, store.Record{Kind: "column", Content: fmt.Sprintf("%s (%s): %s", col, c.Type, desc[c.Name]),
			Metadata: map[string]any{"table": tb.Name, "column": c.Name}})
		notes := []string{desc[c.Name]}
		for _, g := range gl {
			if g.Scope == col {
				notes = append(notes, g.Meaning)
			}
		}
		for _, v := range c.Values {
			content := fmt.Sprintf("%s = '%s'", col, v.Value)
			if m := valueMeaning(v.Value, notes); m != "" {
				content += " (" + m + ")"
			}
			recs = append(recs, store.Record{Kind: "value", Content: content,
				Metadata: map[string]any{"table": tb.Name, "column": c.Name, "value": v.Value}})
		}
	}
	return recs
}

var fragmentSep = regexp.MustCompile(`[;,\n]|\.\s`)

// valueMeaning returns the first fragment of notes (the column doc, then the column's glossary
// answers) that names value as a whole word and says something besides it, e.g. "9 = cancelled".
// ponytail: naive text match on free prose; can pick a fragment that only lists values. Ask the
// describer for per-value meanings if search quality on value records needs it.
func valueMeaning(value string, notes []string) string {
	re := regexp.MustCompile(`(?i)(^|[^\pL\pN_])` + regexp.QuoteMeta(value) + `([^\pL\pN_]|$)`)
	for _, n := range notes {
		for _, f := range fragmentSep.Split(n, -1) {
			f = strings.TrimSpace(f)
			if loc := re.FindStringIndex(f); loc != nil && strings.ContainsFunc(f[:loc[0]]+f[loc[1]:], unicode.IsLetter) {
				return f
			}
		}
	}
	return ""
}
