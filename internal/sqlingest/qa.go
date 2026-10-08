package sqlingest

import (
	"context"
	"encoding/json"
	"fmt"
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
Approved documentation of the table:
{doc?}
If no table is named above, ask the user which table to work on.

1. Call get_glossary with the table name, and with each related table you use. Glossary answers are facts:
   use them for code values, units and relationships (e.g. filter on the code a status name maps to).
2. Call describe_table on the table and on its related tables (declared foreign keys, and relationships the
   documentation names). list_tables shows every available table.
3. Write about 8 questions a business user would really ask about this data, in plain business language
   without column names. Mix: filters on coded values, aggregates and group-bys, time ranges, top-N, and at
   least 2 questions that need a join to a related table.
4. For every question, run its SQL with run_sql before submitting. If it errors, read the error, fix the
   SQL and run it again. If it returns no rows, check the filter values against the data. Only submit SQL
   that ran successfully and answers the question.
5. Finish by calling submit_pairs once with all pairs. SQL rules: one read-only SELECT or WITH query,
   schema-qualified table names, explicit column lists (no SELECT *), meaningful column aliases, no
   trailing semicolon.`

const repairInstruction = `You fix a failing PostgreSQL query of a text-to-SQL system. The user message gives the
question, the failing SQL and the Postgres error.
1. Read the error (message, detail, hint, position) and find the cause.
2. Investigate with your tools: describe_table and column_profile for real column names, types and values,
   get_glossary for the meaning of codes, sample_rows if needed.
3. Test candidate fixes with run_sql until one runs and answers the question.
4. Finish by calling submit_sql with the fixed SQL and a one-sentence explanation of what you changed.
   One read-only SELECT or WITH query, schema-qualified tables, no trailing semicolon.`

type qaArgs struct {
	Pairs []pairArgs `json:"pairs" jsonschema:"about 8 question/SQL pairs, each SQL tested with run_sql"`
}

type pairArgs struct {
	Question string `json:"question" jsonschema:"question in plain business language"`
	SQL      string `json:"sql" jsonschema:"one read-only SELECT/WITH query that ran successfully with run_sql"`
}

type fixArgs struct {
	SQL         string `json:"sql" jsonschema:"the fixed query, tested with run_sql"`
	Explanation string `json:"explanation" jsonschema:"one sentence: what was wrong and what you changed"`
}

// NewQAGenerator writes question/SQL pairs for one table (state keys "table" and "doc").
func NewQAGenerator(llm model.LLM, t *Tools) (agent.Agent, error) {
	return newSubmitAgent[qaArgs](llm, t, "qa_generator", "Writes tested question/SQL pairs for one documented source table.", qaInstruction,
		"submit_pairs", "Submits the finished question/SQL pairs. Call it once, last, after testing every SQL with run_sql.")
}

// NewSQLRepair fixes one failing query given the question, SQL and Postgres error in the user message.
func NewSQLRepair(llm model.LLM, t *Tools) (agent.Agent, error) {
	return newSubmitAgent[fixArgs](llm, t, "sql_repair", "Fixes a failing SQL query for a question, testing candidates with run_sql.", repairInstruction,
		"submit_sql", "Submits the fixed SQL. Call it once, last, after it ran successfully with run_sql.")
}

// newSubmitAgent builds a pipeline agent with the read-only tools plus a submit tool taking T.
func newSubmitAgent[T any](llm model.LLM, t *Tools, name, desc, instr, submitName, submitDesc string) (agent.Agent, error) {
	tools, err := t.All()
	if err != nil {
		return nil, err
	}
	submit, err := submitTool[T](submitName, submitDesc)
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{Name: name, Description: desc, Model: llm, Instruction: instr, Tools: append(tools, submit)})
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
	msg := fmt.Sprintf("Question: %s\n\nFailing SQL:\n%s\n\nPostgres error: %s", p.Question, p.SQL, p.Error)
	var fix fixArgs
	out, err := run(ctx, repair, "repair", table, map[string]any{"table": table}, msg)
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
	out, err := run(ctx, gen, "qa", table, map[string]any{"table": table, "doc": docText(tb)}, "Write question/SQL pairs for "+table+".")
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
