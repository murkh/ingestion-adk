package sqlingest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"ingestion-adk/internal/store"
)

const (
	maxRows       = 20
	explainPrefix = "EXPLAIN (VERBOSE, FORMAT JSON) "
	wrapPrefix    = "SELECT * FROM (\n"
)

var selectRe = regexp.MustCompile(`(?i)^\s*(select|with)\b`)

// checkSelect accepts a single SELECT/WITH query and strips trailing semicolons.
// Multiple statements are rejected later by the extended protocol and the subquery wrap.
func checkSelect(sql string) (string, error) {
	sql = strings.TrimRight(strings.TrimSpace(sql), "; \t\r\n")
	if !selectRe.MatchString(sql) {
		return "", errors.New("only a single read-only SELECT or WITH query is allowed")
	}
	return sql, nil
}

// readOnly runs fn in a read-only source transaction with a 5s statement timeout.
func readOnly(ctx context.Context, src *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return readOnlyTimeout(ctx, src, "5s", fn)
}

func readOnlyTimeout(ctx context.Context, src *pgxpool.Pool, timeout string, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, src, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+timeout+"'"); err != nil {
			return err
		}
		return fn(tx)
	})
}

// runReadOnly runs one SELECT/WITH query and returns at most maxRows rows. Every relation in the
// query plan must be in scope (the included tables). Postgres errors keep detail, hint and position.
// ponytail: scope is a relevance filter, not a security boundary (functions like query_to_xml can
// reach other tables); the read-only role + read-only transaction are the boundary.
func runReadOnly(ctx context.Context, src *pgxpool.Pool, scope map[string]store.TableInfo, sql string) (store.Rows, error) {
	return runQuery(ctx, src, scope, sql, maxRows, "5s")
}

// runQuery is runReadOnly with a row limit (-1 = every row) and statement timeout.
func runQuery(ctx context.Context, src *pgxpool.Pool, scope map[string]store.TableInfo, sql string, limit int, timeout string) (store.Rows, error) {
	sql, err := checkSelect(sql)
	if err != nil {
		return store.Rows{}, err
	}
	wrapped := wrapPrefix + sql + "\n) q"
	if limit >= 0 {
		wrapped += fmt.Sprintf(" LIMIT %d", limit+1)
	}
	offset := len(explainPrefix) + len(wrapPrefix)
	var out store.Rows
	err = readOnlyTimeout(ctx, src, timeout, func(tx pgx.Tx) error {
		rels, err := planRelations(ctx, tx, wrapped)
		if err != nil {
			return err
		}
		var bad []string
		for r := range rels {
			if _, ok := scope[r]; !ok {
				bad = append(bad, r)
			}
		}
		if len(bad) > 0 {
			slices.Sort(bad)
			return fmt.Errorf("query uses tables that are excluded or unknown: %s", strings.Join(bad, ", "))
		}
		offset = len(wrapPrefix)
		rows, err := tx.Query(ctx, wrapped, pgx.QueryResultFormats{pgx.TextFormatCode})
		if err != nil {
			return err
		}
		if out, err = collect(rows, limit); err != nil || !out.Truncated {
			return err
		}
		// The agent sees a preview; give it the full size so it neither counts rows nor runs a helper COUNT.
		return tx.QueryRow(ctx, "SELECT count(*) FROM (\n"+sql+"\n) q").Scan(&out.TotalRows)
	})
	return out, pgDetail(err, offset)
}

// planRelations returns "schema.table" for every relation sql scans, from its EXPLAIN plan.
func planRelations(ctx context.Context, tx pgx.Tx, sql string) (map[string]bool, error) {
	var plan any
	if err := tx.QueryRow(ctx, explainPrefix+sql).Scan(&plan); err != nil {
		return nil, err
	}
	rels := map[string]bool{}
	relations(plan, rels)
	return rels, nil
}

// relations collects "schema.table" for every relation scanned in an EXPLAIN (VERBOSE, FORMAT JSON) plan.
func relations(node any, out map[string]bool) {
	switch n := node.(type) {
	case map[string]any:
		if rel, ok := n["Relation Name"].(string); ok {
			schema, _ := n["Schema"].(string)
			out[schema+"."+rel] = true
		}
		for _, v := range n {
			relations(v, out)
		}
	case []any:
		for _, v := range n {
			relations(v, out)
		}
	}
}

// pgDetail appends a Postgres error's detail, hint and position (relative to the caller's SQL,
// i.e. minus the offset of our wrapper) so an agent can fix its query.
func pgDetail(err error, offset int) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return err
	}
	var extra string
	if pe.Detail != "" {
		extra += "; detail: " + pe.Detail
	}
	if pe.Hint != "" {
		extra += "; hint: " + pe.Hint
	}
	if p := int(pe.Position) - offset; pe.Position > 0 && p > 0 {
		extra += fmt.Sprintf("; at character %d of your SQL", p)
	}
	return fmt.Errorf("%w%s", err, extra)
}

// Tools are the read-only source-DB tools the pipeline agents use. Table arguments are limited to
// tables marked included in rag.tables.
type Tools struct {
	Src   *pgxpool.Pool
	Store *store.Store
}

// includedTables returns the tables marked included in rag.tables, by name.
func includedTables(ctx context.Context, st *store.Store) (map[string]store.Table, error) {
	all, err := st.Tables(ctx)
	if err != nil {
		return nil, err
	}
	m := map[string]store.Table{}
	for _, tb := range all {
		if tb.Included {
			m[tb.Name] = tb
		}
	}
	return m, nil
}

func (t *Tools) scope(ctx context.Context) (map[string]store.TableInfo, error) {
	tables, err := includedTables(ctx, t.Store)
	if err != nil {
		return nil, err
	}
	m := map[string]store.TableInfo{}
	for n, tb := range tables {
		m[n] = tb.Info
	}
	if len(m) == 0 {
		return nil, errors.New("no included tables: run introspection at /review/tables first")
	}
	return m, nil
}

func lookup(scope map[string]store.TableInfo, name string) (store.TableInfo, error) {
	info, ok := scope[name]
	if !ok {
		return info, fmt.Errorf("unknown or excluded table %q; available: %s", name, strings.Join(slices.Sorted(maps.Keys(scope)), ", "))
	}
	return info, nil
}

type noArgs struct{}

type tableArgs struct {
	Table string `json:"table" jsonschema:"schema-qualified table name as returned by list_tables, e.g. public.orders"`
}

type columnArgs struct {
	Table  string `json:"table" jsonschema:"schema-qualified table name as returned by list_tables"`
	Column string `json:"column" jsonschema:"column name"`
}

type sqlArgs struct {
	SQL string `json:"sql" jsonschema:"one read-only SELECT or WITH query; schema-qualify tables"`
}

type askArgs struct {
	Table    string `json:"table" jsonschema:"schema-qualified table name as returned by list_tables"`
	Column   string `json:"column" jsonschema:"column name, or empty for a question about the whole table"`
	Question string `json:"question" jsonschema:"one specific question for a human who knows the data"`
	Guess    string `json:"guess" jsonschema:"your best guess at the answer"`
}

type askResult struct {
	Status string `json:"status"`
}

type tableSummary struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
}

type tableList struct {
	Tables []tableSummary `json:"tables"`
}

type columnProfile struct {
	Rows      int64         `json:"rows"`
	NonNull   int64         `json:"non_null"`
	Distinct  int64         `json:"distinct"`
	Min       *string       `json:"min,omitempty"`
	Max       *string       `json:"max,omitempty"`
	TopValues []store.Value `json:"top_values"`
}

// listColumns is how many column names a list_tables summary shows.
const listColumns = 8

// summary is a table's list_tables line: description (doc, else comment), row estimate, first column names.
func summary(tb store.Table) string {
	desc := tb.Info.Comment
	if tb.Doc != nil && tb.Doc.Description != "" {
		desc = tb.Doc.Description
	}
	cols := make([]string, 0, listColumns+1)
	for _, c := range tb.Info.Columns[:min(len(tb.Info.Columns), listColumns)] {
		cols = append(cols, c.Name)
	}
	if n := len(tb.Info.Columns) - listColumns; n > 0 {
		cols = append(cols, fmt.Sprintf("... (+%d more)", n))
	}
	s := fmt.Sprintf("~%d rows; columns: %s", tb.Info.RowEstimate, strings.Join(cols, ", "))
	if desc != "" {
		s = trunc(desc) + "; " + s
	}
	return s
}

func (t *Tools) listTables(ctx agent.Context, _ noArgs) (tableList, error) {
	tables, err := includedTables(ctx, t.Store)
	if err != nil {
		return tableList{}, err
	}
	out := tableList{Tables: []tableSummary{}}
	for _, name := range slices.Sorted(maps.Keys(tables)) {
		out.Tables = append(out.Tables, tableSummary{Name: name, Summary: summary(tables[name])})
	}
	return out, nil
}

type schemaText struct {
	Schema string `json:"schema"`
}

// describeTable returns tableContext text: compact schema, sample rows and glossary entries.
func (t *Tools) describeTable(ctx agent.Context, a tableArgs) (schemaText, error) {
	tables, err := includedTables(ctx, t.Store)
	if err != nil {
		return schemaText{}, err
	}
	scope := map[string]store.TableInfo{}
	for n, tb := range tables {
		scope[n] = tb.Info
	}
	if _, err := lookup(scope, a.Table); err != nil {
		return schemaText{}, err
	}
	tb := tables[a.Table]
	s, err := tableContext(ctx, t.Store, tb.Info, tb.Doc)
	return schemaText{s}, err
}

func (t *Tools) columnProfile(ctx agent.Context, a columnArgs) (columnProfile, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return columnProfile{}, err
	}
	info, err := lookup(scope, a.Table)
	if err != nil {
		return columnProfile{}, err
	}
	if !slices.ContainsFunc(info.Columns, func(c store.Column) bool { return c.Name == a.Column }) {
		return columnProfile{}, fmt.Errorf("table %s has no column %q", a.Table, a.Column)
	}
	tbl, col := pgx.Identifier{info.Schema, info.Table}.Sanitize(), pgx.Identifier{a.Column}.Sanitize()
	var p columnProfile
	err = readOnly(ctx, t.Src, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT count(*), count(%s), count(DISTINCT %[1]s::text) FROM %s", col, tbl)).
			Scan(&p.Rows, &p.NonNull, &p.Distinct); err != nil {
			return err
		}
		var err error
		if p.TopValues, err = topValues(ctx, tx, tbl, a.Column, 10); err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { // savepoint: min/max fails for unordered types
			return sp.QueryRow(ctx, fmt.Sprintf("SELECT min(%s)::text, max(%[1]s)::text FROM %s", col, tbl)).Scan(&p.Min, &p.Max)
		})
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "42883" { // undefined_function: no ordering for this type (boolean, json, ...)
			err = nil
		}
		return err
	})
	return p, err
}

// previewLimit matches a trailing LIMIT equal to the preview cap: the agent copying the cap into its query.
var previewLimit = regexp.MustCompile(fmt.Sprintf(`(?i)\bLIMIT\s+%d\s*;?\s*$`, maxRows))

func (t *Tools) runSQL(ctx agent.Context, a sqlArgs) (store.Rows, error) {
	if previewLimit.MatchString(a.SQL) {
		return store.Rows{}, fmt.Errorf("remove LIMIT %[1]d: the %[1]d-row preview cap is applied for you, and the SQL you show must return the full answer. If the user asked for exactly %[1]d rows, write FETCH FIRST %[1]d ROWS ONLY", maxRows)
	}
	scope, err := t.scope(ctx)
	if err != nil {
		return store.Rows{}, err
	}
	rows, err := runReadOnly(ctx, t.Src, scope, a.SQL)
	for _, r := range rows.Rows {
		for i, v := range r {
			if v != nil {
				c := truncTo(*v, maxCell)
				r[i] = &c
			}
		}
	}
	return rows, err
}

// Query runs sql like the run_sql tool does but returns every row (60s timeout), for callers outside
// an agent (the eval harness compares full result sets).
func (t *Tools) Query(ctx context.Context, sql string) (store.Rows, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return store.Rows{}, err
	}
	return runQuery(ctx, t.Src, scope, sql, -1, "60s")
}

// askHuman records a question on the table's doc for the review page; it does not block.
func (t *Tools) askHuman(ctx agent.Context, a askArgs) (askResult, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return askResult{}, err
	}
	info, err := lookup(scope, a.Table)
	if err != nil {
		return askResult{}, err
	}
	if a.Column != "" && !slices.ContainsFunc(info.Columns, func(c store.Column) bool { return c.Name == a.Column }) {
		return askResult{}, fmt.Errorf("table %s has no column %q", a.Table, a.Column)
	}
	if strings.TrimSpace(a.Question) == "" {
		return askResult{}, errors.New("question is empty")
	}
	if err := t.Store.AddQuestion(ctx, a.Table, store.Question{Column: a.Column, Question: a.Question, Guess: a.Guess}); err != nil {
		return askResult{}, err
	}
	return askResult{Status: "recorded; a human will answer it in review, continue with your best guess marked (unconfirmed)"}, nil
}

type searchArgs struct {
	Query string `json:"query" jsonschema:"the question or phrase to look up"`
	Kind  string `json:"kind,omitempty" jsonschema:"optional: table, column, value, qa_pair or doc_chunk; empty = all kinds"`
	K     int    `json:"k,omitempty" jsonschema:"optional: number of hits, 1 to 20 (default 8)"`
}

type searchHit struct {
	Kind     string         `json:"kind"`
	Source   string         `json:"source"`
	Content  string         `json:"content"`
	Distance float64        `json:"distance"`
	Metadata map[string]any `json:"metadata"`
}

type searchResult struct {
	Hits []searchHit `json:"hits"`
}

func (t *Tools) searchKnowledge(ctx agent.Context, a searchArgs) (searchResult, error) {
	if strings.TrimSpace(a.Query) == "" {
		return searchResult{}, errors.New("query is empty")
	}
	kinds := store.Kinds
	if a.Kind != "" {
		if !slices.Contains(store.Kinds, a.Kind) {
			return searchResult{}, fmt.Errorf("unknown kind %q; valid: %s (or empty for all)", a.Kind, strings.Join(store.Kinds, ", "))
		}
		kinds = []string{a.Kind}
	}
	k := 8
	if a.K > 0 {
		k = min(a.K, maxRows)
	}
	hits, err := t.Store.Search(ctx, store.QueryPrefix+a.Query, kinds, k)
	if err != nil {
		return searchResult{}, err
	}
	out := searchResult{Hits: make([]searchHit, len(hits))}
	for i, h := range hits {
		for _, k := range []string{"embed_model", "chunk", "tables"} { // not needed to answer; keeps sql, table, column, value, heading
			delete(h.Metadata, k)
		}
		if r := []rune(h.Content); h.Kind == "doc_chunk" && len(r) > maxChunk {
			h.Content = string(r[:maxChunk-1]) + "…"
		}
		out.Hits[i] = searchHit{Kind: h.Kind, Source: h.Source, Content: h.Content, Distance: h.Distance, Metadata: h.Metadata}
	}
	return out, nil
}

// ponytail: fixed rune cut on document chunks; raise it (or cut at a sentence) if answers miss chunk tails.
const maxChunk = 1500

// Select returns the named tools, in order. Available: list_tables, describe_table, column_profile, run_sql,
// search_knowledge, ask_human. Each agent gets only what its role needs (every declaration is billed per call).
func (t *Tools) Select(names ...string) ([]tool.Tool, error) {
	all := map[string]func() (tool.Tool, error){
		"list_tables": func() (tool.Tool, error) {
			return functiontool.New(functiontool.Config{Name: "list_tables",
				Description: "Lists the source tables you may use: description, row estimate and first column names. Call describe_table only on the tables you will query."}, t.listTables)
		},
		"describe_table": func() (tool.Tool, error) {
			return functiontool.New(functiontool.Config{Name: "describe_table",
				Description: "Compact schema of one table: columns with types, primary/foreign keys, coded values of low-cardinality columns and descriptions, plus sample rows and glossary entries (human answers; treat as facts)."}, t.describeTable)
		},
		"column_profile": func() (tool.Tool, error) {
			return functiontool.New(functiontool.Config{Name: "column_profile",
				Description: "Exact profile of one column: row count, non-null count, distinct count, min/max (if orderable) and the 10 most frequent values."}, t.columnProfile)
		},
		"run_sql": func() (tool.Tool, error) {
			return functiontool.New(functiontool.Config{Name: "run_sql",
				Description: "Runs one read-only SELECT/WITH query (5s timeout) and returns a preview of at most 20 rows (when there are more: truncated: true and total_rows, the full result size), or the Postgres error with detail, hint and position so you can fix the query. The preview cap is applied for you: do not add LIMIT unless the user asked for a number of rows."}, t.runSQL)
		},
		"search_knowledge": func() (tool.Tool, error) {
			return functiontool.New(functiontool.Config{Name: "search_knowledge",
				Description: "Semantic search over the knowledge base: table and column descriptions, coded values with their meanings, " +
					"approved question→SQL examples (metadata.sql) and document chunks (source = file or URL, metadata.heading). " +
					"Lower distance = closer match."}, t.searchKnowledge)
		},
		"ask_human": func() (tool.Tool, error) {
			return functiontool.New(functiontool.Config{Name: "ask_human",
				Description: "Records a question for a human reviewer about something the data does not settle (meaning of a code, unit or currency, an implicit relationship, the table's purpose). Does not wait for the answer."}, t.askHuman)
		},
	}
	out := make([]tool.Tool, len(names))
	for i, n := range names {
		mk, ok := all[n]
		if !ok {
			return nil, fmt.Errorf("unknown tool %q", n)
		}
		var err error
		if out[i], err = mk(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
