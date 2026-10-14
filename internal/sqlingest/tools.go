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
	return pgx.BeginTxFunc(ctx, src, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '5s'"); err != nil {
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
	sql, err := checkSelect(sql)
	if err != nil {
		return store.Rows{}, err
	}
	wrapped := wrapPrefix + sql + fmt.Sprintf("\n) q LIMIT %d", maxRows+1)
	offset := len(explainPrefix) + len(wrapPrefix)
	var out store.Rows
	err = readOnly(ctx, src, func(tx pgx.Tx) error {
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
		out, err = collect(rows, maxRows)
		return err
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

func (t *Tools) scope(ctx context.Context) (map[string]store.TableInfo, error) {
	all, err := t.Store.Tables(ctx)
	if err != nil {
		return nil, err
	}
	m := map[string]store.TableInfo{}
	for _, tb := range all {
		if tb.Included {
			m[tb.Name] = tb.Info
		}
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

type sampleArgs struct {
	Table string `json:"table" jsonschema:"schema-qualified table name as returned by list_tables"`
	Limit int    `json:"limit" jsonschema:"number of rows, 1 to 20"`
}

type columnArgs struct {
	Table  string `json:"table" jsonschema:"schema-qualified table name as returned by list_tables"`
	Column string `json:"column" jsonschema:"column name"`
}

type sqlArgs struct {
	SQL string `json:"sql" jsonschema:"one read-only SELECT or WITH query; schema-qualify tables"`
}

type glossaryArgs struct {
	Scope string `json:"scope" jsonschema:"table (public.orders) or table.column (public.orders.stat_cd); a table also returns its columns' entries"`
}

type askArgs struct {
	Table    string `json:"table" jsonschema:"schema-qualified table name as returned by list_tables"`
	Column   string `json:"column" jsonschema:"column name, or empty for a question about the whole table"`
	Question string `json:"question" jsonschema:"one specific question for a human who knows the data"`
	Guess    string `json:"guess" jsonschema:"your best guess at the answer"`
}

type glossaryResult struct {
	Entries []store.GlossaryEntry `json:"entries"`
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

func (t *Tools) listTables(ctx agent.Context, _ noArgs) (tableList, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return tableList{}, err
	}
	out := tableList{Tables: []tableSummary{}}
	for _, name := range slices.Sorted(maps.Keys(scope)) {
		info := scope[name]
		cols := make([]string, len(info.Columns))
		for i, c := range info.Columns {
			cols[i] = c.Name
		}
		s := fmt.Sprintf("~%d rows; columns: %s", info.RowEstimate, strings.Join(cols, ", "))
		if info.Comment != "" {
			s = info.Comment + "; " + s
		}
		out.Tables = append(out.Tables, tableSummary{Name: name, Summary: s})
	}
	return out, nil
}

func (t *Tools) describeTable(ctx agent.Context, a tableArgs) (store.TableInfo, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return store.TableInfo{}, err
	}
	return lookup(scope, a.Table)
}

func (t *Tools) sampleRows(ctx agent.Context, a sampleArgs) (store.Rows, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return store.Rows{}, err
	}
	info, err := lookup(scope, a.Table)
	if err != nil {
		return store.Rows{}, err
	}
	limit := min(max(a.Limit, 1), maxRows)
	return runReadOnly(ctx, t.Src, scope, fmt.Sprintf("SELECT * FROM %s LIMIT %d", pgx.Identifier{info.Schema, info.Table}.Sanitize(), limit))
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

func (t *Tools) runSQL(ctx agent.Context, a sqlArgs) (store.Rows, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return store.Rows{}, err
	}
	return runReadOnly(ctx, t.Src, scope, a.SQL)
}

// Query runs sql like the run_sql tool does, for callers outside an agent (the eval harness).
func (t *Tools) Query(ctx context.Context, sql string) (store.Rows, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return store.Rows{}, err
	}
	return runReadOnly(ctx, t.Src, scope, sql)
}

func (t *Tools) getGlossary(ctx agent.Context, a glossaryArgs) (glossaryResult, error) {
	e, err := t.Store.Glossary(ctx, a.Scope)
	if e == nil {
		e = []store.GlossaryEntry{}
	}
	return glossaryResult{Entries: e}, err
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

// AskHuman returns the ask_human tool, kept out of All so chat agents do not file review questions.
func (t *Tools) AskHuman() (tool.Tool, error) {
	return functiontool.New(functiontool.Config{Name: "ask_human",
		Description: "Records a question for a human reviewer about something the data does not settle (meaning of a code, unit or currency, an implicit relationship, the table's purpose). Does not wait for the answer."}, t.askHuman)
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
		delete(h.Metadata, "embed_model")
		out.Hits[i] = searchHit{Kind: h.Kind, Source: h.Source, Content: h.Content, Distance: h.Distance, Metadata: h.Metadata}
	}
	return out, nil
}

// Search returns the search_knowledge tool, kept out of All so the pipeline agents are unchanged.
func (t *Tools) Search() (tool.Tool, error) {
	return functiontool.New(functiontool.Config{Name: "search_knowledge",
		Description: "Semantic search over the knowledge base: table and column descriptions, coded values with their meanings, " +
			"approved question→SQL examples (metadata.sql) and document chunks (source = file or URL, metadata.heading). " +
			"Lower distance = closer match."}, t.searchKnowledge)
}

// All returns the read-only tools: list_tables, describe_table, sample_rows, column_profile, run_sql, get_glossary.
func (t *Tools) All() ([]tool.Tool, error) {
	var errs []error
	mk := func(tl tool.Tool, err error) tool.Tool {
		errs = append(errs, err)
		return tl
	}
	tools := []tool.Tool{
		mk(functiontool.New(functiontool.Config{Name: "list_tables",
			Description: "Lists the source tables you may use, each with row estimate, columns and comment."}, t.listTables)),
		mk(functiontool.New(functiontool.Config{Name: "describe_table",
			Description: "Full introspection of one table: column types, nullability, defaults, comments, primary/foreign keys, sample rows, and every distinct value (with counts) of low-cardinality columns."}, t.describeTable)),
		mk(functiontool.New(functiontool.Config{Name: "sample_rows",
			Description: "Returns up to 20 rows of a table; values are in Postgres text form, null = NULL."}, t.sampleRows)),
		mk(functiontool.New(functiontool.Config{Name: "column_profile",
			Description: "Exact profile of one column: row count, non-null count, distinct count, min/max (if orderable) and the 10 most frequent values."}, t.columnProfile)),
		mk(functiontool.New(functiontool.Config{Name: "run_sql",
			Description: "Runs one read-only SELECT/WITH query (5s timeout, at most 20 rows returned) and returns the rows, or the Postgres error with detail, hint and position so you can fix the query."}, t.runSQL)),
		mk(functiontool.New(functiontool.Config{Name: "get_glossary",
			Description: "Human answers to earlier questions about a table or column (term = the question, meaning = the answer). Treat them as facts."}, t.getGlossary)),
	}
	return tools, errors.Join(errs...)
}

type schemaText struct {
	Schema string `json:"schema"`
}

// describeTableText is describe_table for the chat assistant: the compact renderTable text, no samples.
func (t *Tools) describeTableText(ctx agent.Context, a tableArgs) (schemaText, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return schemaText{}, err
	}
	info, err := lookup(scope, a.Table)
	if err != nil {
		return schemaText{}, err
	}
	tb, err := t.Store.Table(ctx, a.Table)
	if err != nil {
		return schemaText{}, err
	}
	return schemaText{renderTable(info, tb.Doc)}, nil
}

// Chat returns the chat assistant's tools: All with a compact describe_table, plus search_knowledge.
// Tool names match All so traces and prompts stay stable.
func (t *Tools) Chat() ([]tool.Tool, error) {
	tools, err := t.All()
	if err != nil {
		return nil, err
	}
	describe, err := functiontool.New(functiontool.Config{Name: "describe_table",
		Description: "Compact schema of one table: columns with types, primary/foreign keys, coded values of low-cardinality columns, and descriptions."}, t.describeTableText)
	if err != nil {
		return nil, err
	}
	search, err := t.Search()
	if err != nil {
		return nil, err
	}
	for i, tl := range tools {
		if tl.Name() == "describe_table" {
			tools[i] = describe
		}
	}
	return append(tools, search), nil
}
