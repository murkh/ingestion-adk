package sqlingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"

	"ingestion-adk/internal/store"
)

const (
	maxAutoRepairs = 2
	previewRows    = 3
)

// No curly braces in instructions except state placeholders.
const qaInstruction = `You write question/SQL pairs for a text-to-SQL system over a PostgreSQL source database.
Table: {table?}
If no table is named above, ask the user which table to work on.

The user message gives the table's approved documentation and the schema, sample rows and glossary of the table
and its related tables. Glossary answers are facts: use them for code values, units and relationships (e.g.
filter on the code a status name maps to).
1. Write about 8 questions a business user would really ask about this data, in plain business language
   without column names. Mix: filters on coded values, aggregates and group-bys, time ranges, top-N, and at
   least 2 questions that need a join to a related table.
2. Call submit_pairs with all pairs as soon as they are written; do not test them first. It runs every SQL and,
   if any fails, returns each failing pair's Postgres error: fix or drop those pairs and call submit_pairs
   again with all pairs. Use run_sql only to check that a filter value really returns rows.
   SQL rules: one read-only SELECT or WITH query, schema-qualified table names, explicit column lists
   (no SELECT *), meaningful column aliases, no trailing semicolon.`

const repairInstruction = `You fix a failing PostgreSQL query of a text-to-SQL system. The user message gives the
question, the failing SQL, the Postgres error and the schema, sample rows and glossary of the tables involved.
1. Read the error (message, detail, hint, position) and find the cause in the given schema.
2. Call submit_sql with the fixed SQL and a one-sentence explanation of what you changed. It runs the SQL; if it
   fails you get the Postgres error: fix it and call submit_sql again. Call describe_table only for a table
   whose schema was not given. One read-only SELECT or WITH query, schema-qualified tables, no trailing semicolon.`

type qaArgs struct {
	Pairs []pairArgs `json:"pairs" jsonschema:"about 8 question/SQL pairs"`
}

type pairArgs struct {
	Question string `json:"question" jsonschema:"question in plain business language"`
	SQL      string `json:"sql" jsonschema:"one read-only SELECT/WITH query answering the question"`
}

type fixArgs struct {
	SQL         string `json:"sql" jsonschema:"the fixed query"`
	Explanation string `json:"explanation" jsonschema:"one sentence: what was wrong and what you changed"`
}

// NewQAGenerator writes question/SQL pairs for one table (state key "table"; context in the user message).
func NewQAGenerator(llm model.LLM, t *Tools) (agent.Agent, error) {
	return newSubmitAgent(llm, t, "qa_generator", "Writes tested question/SQL pairs for one documented source table.", qaInstruction,
		[]string{"run_sql"}, "submit_pairs", "Submits the question/SQL pairs. Runs every SQL first and returns the errors of failing pairs instead of submitting.", t.checkPairs)
}

// NewSQLRepair fixes one failing query given the question, SQL, Postgres error and schema in the user message.
func NewSQLRepair(llm model.LLM, t *Tools) (agent.Agent, error) {
	return newSubmitAgent(llm, t, "sql_repair", "Fixes a failing SQL query for a question.", repairInstruction,
		[]string{"describe_table"}, "submit_sql", "Submits the fixed SQL. Runs it first and returns the Postgres error instead of submitting if it fails.", t.checkSQL)
}

// newSubmitAgent builds a pipeline agent with the named tools plus a submit tool taking T, gated by check.
func newSubmitAgent[T any](llm model.LLM, t *Tools, name, desc, instr string, toolNames []string, submitName, submitDesc string, check func(context.Context, T) error) (agent.Agent, error) {
	tools, err := t.Select(toolNames...)
	if err != nil {
		return nil, err
	}
	submit, err := submitTool(submitName, submitDesc, check)
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{Name: name, Description: desc, Model: llm, Instruction: instr, Tools: append(tools, submit),
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{budgetRequest}})
}

// checkSQL is submit_sql's gate: the fixed SQL must run (same rules as run_sql).
func (t *Tools) checkSQL(ctx context.Context, a fixArgs) error {
	if _, err := t.Query(ctx, a.SQL); err != nil {
		return fmt.Errorf("SQL validation failed; fix the query and call submit_sql again: %w", err)
	}
	return nil
}

// checkPairs is submit_pairs' gate: every pair's SQL must run; the error lists each failing pair.
func (t *Tools) checkPairs(ctx context.Context, a qaArgs) error {
	if len(a.Pairs) == 0 {
		return errors.New("no pairs submitted")
	}
	scope, err := t.scope(ctx)
	if err != nil {
		return err
	}
	var bad []string
	for i, p := range a.Pairs {
		if _, err := runReadOnly(ctx, t.Src, scope, p.SQL); err != nil {
			bad = append(bad, fmt.Sprintf("pair[%d] (%q): %v", i, p.Question, err))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%d of %d pairs failed; fix or drop them and call submit_pairs again with all pairs:\n%s",
			len(bad), len(a.Pairs), strings.Join(bad, "\n"))
	}
	return nil
}

// pipelineContext is the user-message context of qa_generator and sql_repair: the table's approved doc, then
// tableContext of the table, its foreign-key targets and every other included table text names (whole word,
// schema-qualified or bare). The table itself is rendered without its doc, which is given in full above it.
func pipelineContext(ctx context.Context, st *store.Store, table, text string) (string, error) {
	tables, err := includedTables(ctx, st)
	if err != nil {
		return "", err
	}
	tb, ok := tables[table]
	if !ok {
		return "", fmt.Errorf("%s is not an included table", table)
	}
	names := []string{table}
	add := func(n string) {
		if _, ok := tables[n]; ok && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, fk := range tb.Info.ForeignKeys {
		add(fk.RefTable)
	}
	for _, n := range slices.Sorted(maps.Keys(tables)) {
		if regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(tables[n].Info.Table) + `\b`).MatchString(text) {
			add(n)
		}
	}
	var b strings.Builder
	if tb.Doc != nil {
		b.WriteString("<documentation table=\"" + table + "\">\n" + docText(tb) + "</documentation>\n\n")
	}
	b.WriteString("<schema>")
	for _, n := range names {
		doc := tables[n].Doc
		if n == table {
			doc = nil
		}
		s, err := tableContext(ctx, st, tables[n].Info, doc)
		if err != nil {
			return "", err
		}
		b.WriteString("\n" + s + "\n")
	}
	b.WriteString("</schema>")
	return b.String(), nil
}

// ValidateSQL is the deterministic gate: the query must be a single SELECT/WITH over included tables
// and run in a read-only transaction within 5s. Returns up to previewRows rows.
func (t *Tools) ValidateSQL(ctx context.Context, sql string) (store.Rows, error) {
	scope, err := t.scope(ctx)
	if err != nil {
		return store.Rows{}, err
	}
	rows, err := runReadOnly(ctx, t.Src, scope, sql)
	if len(rows.Rows) > previewRows {
		rows.Rows, rows.Truncated = rows.Rows[:previewRows], true
	}
	return rows, err
}

// Validate runs ValidateSQL on the pair's SQL and records the outcome on the pair.
func (t *Tools) Validate(ctx context.Context, p *store.QAPair) {
	rows, err := t.ValidateSQL(ctx, p.SQL)
	p.Valid, p.Error, p.Preview = err == nil, "", rows
	if err != nil {
		p.Error = err.Error()
	}
}

// Repair runs sql_repair once on an invalid pair: the current SQL and error move to the pair's repair
// history and the agent's SQL is validated in their place. An agent failure is recorded as the fix.
func (t *Tools) Repair(ctx context.Context, repair agent.Agent, table string, p *store.QAPair) {
	var fix fixArgs
	schema, err := pipelineContext(ctx, t.Store, table, p.SQL)
	var out string
	if err == nil {
		msg := fmt.Sprintf("Question: %s\n\nFailing SQL:\n%s\n\nPostgres error: %s\n\n%s", p.Question, p.SQL, p.Error, schema)
		out, err = run(ctx, repair, "repair", table, map[string]any{"table": table}, msg)
	}
	if err == nil {
		err = json.Unmarshal([]byte(out), &fix)
	}
	if err != nil {
		p.Repairs = append(p.Repairs, store.Repair{SQL: p.SQL, Error: p.Error, Fix: "repair agent failed: " + err.Error()})
		return
	}
	p.Repairs = append(p.Repairs, store.Repair{SQL: p.SQL, Error: p.Error, Fix: fix.Explanation})
	p.SQL = fix.SQL
	t.Validate(ctx, p)
}

// GenerateQA runs qa_generator on a table with an approved doc, validates every pair and auto-repairs
// failures (up to maxAutoRepairs each). Approved pairs are kept; the rest are replaced. Status → qa_ready.
func GenerateQA(ctx context.Context, gen, repair agent.Agent, t *Tools, table string) error {
	tb, err := t.Store.Table(ctx, table)
	if err != nil {
		return err
	}
	if tb.Doc == nil {
		return fmt.Errorf("%s has no doc", table)
	}
	schema, err := pipelineContext(ctx, t.Store, table, docText(tb))
	if err != nil {
		return err
	}
	out, err := run(ctx, gen, "qa", table, map[string]any{"table": table}, "Write question/SQL pairs for "+table+".\n\n"+schema)
	if err != nil {
		return err
	}
	var got qaArgs
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		return fmt.Errorf("qa_generator output is not the expected JSON: %w", err)
	}
	pairs := make([]store.QAPair, len(got.Pairs))
	for i, p := range got.Pairs {
		pairs[i] = store.QAPair{Question: strings.TrimSpace(p.Question), SQL: strings.TrimSpace(p.SQL)}
	}
	var g errgroup.Group
	g.SetLimit(4)
	for i := range pairs {
		g.Go(func() error {
			p := &pairs[i]
			t.Validate(ctx, p)
			for n := 0; !p.Valid && n < maxAutoRepairs; n++ {
				t.Repair(ctx, repair, table, p)
			}
			return nil
		})
	}
	g.Wait()

	var keep []store.QAPair
	seen := map[string]bool{}
	for _, p := range tb.QAPairs {
		if p.Approved {
			keep = append(keep, p)
			seen[strings.ToLower(p.Question)] = true
		}
	}
	for _, p := range pairs {
		if k := strings.ToLower(p.Question); !seen[k] {
			keep = append(keep, p)
			seen[k] = true
		}
	}
	return t.Store.SaveQAPairs(ctx, table, "qa_ready", keep)
}

// docText renders the approved doc for the qa_generator instruction.
func docText(tb store.Table) string {
	types := map[string]string{}
	for _, c := range tb.Info.Columns {
		types[c.Name] = c.Type
	}
	var b strings.Builder
	b.WriteString(tb.Doc.Description + "\nColumns:\n")
	for _, c := range tb.Doc.Columns {
		fmt.Fprintf(&b, "- %s (%s): %s\n", c.Name, types[c.Name], c.Description)
	}
	return b.String()
}
