package sqlingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"ingestion-adk/internal/store"
)

// outputKey is the session-state key every pipeline agent's submit tool writes its output to.
const outputKey = "output"

// No curly braces in instructions: ADK treats them as state placeholders.
const explorerInstruction = `You answer questions about a PostgreSQL source database using your tools.
Ground every statement in tool results: list_tables to see what exists, describe_table for columns, keys,
comments and low-cardinality values, sample_rows and column_profile for data, run_sql to test queries.
Never guess the meaning of codes, units or relationships; if the data does not settle it, say so.
Only included tables are available; if a tool refuses a table, tell the user it is excluded or unknown.
When run_sql returns an error, fix the query and retry.`

// NewExplorer is a chat agent over the source-DB tools, for exercising them from the ADK web UI.
func NewExplorer(llm model.LLM, t *Tools) (agent.Agent, error) {
	tools, err := t.All()
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{
		Name:        "explorer",
		Description: "Answers questions about the source database through read-only tools.",
		Model:       llm,
		Instruction: explorerInstruction,
		Tools:       tools,
	})
}

const assistantInstruction = `You answer users' questions about a warehouse business from two sources: its PostgreSQL
database (through read-only SQL) and its ingested documents (policies, procedures, manuals).

1. Always call search_knowledge with the user's question first. Hits are table and column descriptions, coded
   values with their meanings, approved question→SQL examples (kind qa_pair, SQL in metadata.sql) and document
   chunks (kind doc_chunk). Search again with other wording or a kind filter if the hits are not relevant.
2. Questions about data (counts, totals, lists, statuses, dates):
   - If a qa_pair hit asks the same or nearly the same question, start from its SQL and adapt it.
   - Use column and value hits to pick the right columns and code values; check unclear codes with
     get_glossary and columns with describe_table. Never guess what a code or unit means.
   - Run the query with run_sql. It returns at most 20 rows, so aggregate in SQL (count, sum, group by)
     rather than counting rows yourself. If it errors, fix the query and retry.
   - Answer with the result in plain words, then show the SQL you ran.
3. Questions about policies or procedures: answer from doc_chunk hits only, and cite each source and heading used.
4. If a question needs both, use both.
5. If neither the data nor the documents settle the question, say so plainly. Never invent numbers, codes,
   units or policies. If a tool refuses a table, tell the user it is excluded or unknown.`

// NewAssistant is the user-facing chat agent: knowledge search plus the read-only source-DB tools.
func NewAssistant(llm model.LLM, t *Tools) (agent.Agent, error) {
	tools, err := t.All()
	if err != nil {
		return nil, err
	}
	search, err := t.Search()
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{
		Name:        "assistant",
		Description: "Answers user questions from the database (via SQL) and the ingested documents.",
		Model:       llm,
		Instruction: assistantInstruction,
		Tools:       append(tools, search),
	})
}

// The only placeholder is the table, from session state; everything else comes through tools.
const describerInstruction = `You document one table of a PostgreSQL source database for a text-to-SQL system.
Table to describe: {table?}
If no table is named above, ask the user which table to describe.

Work in this order. Do not write the final answer until steps 1 to 4 are done.
1. Call get_glossary with the table name. It holds human answers to earlier questions: treat them as
   facts, use them in your descriptions, and never ask again about anything they settle.
2. Call describe_table, and list_tables to see the other tables.
3. Probe with run_sql. For every column that looks like a reference to another table (names like x_id,
   cust_id, ref_...) but has no declared foreign key, count how many of its distinct values match the
   other table's key, e.g. SELECT count(DISTINCT o.cust_id), count(DISTINCT c.id) FROM public.orders o
   LEFT JOIN public.customers c ON c.id = o.cust_id. Use column_profile or sample_rows for unclear columns.
4. Call ask_human, once per open point, for every point that the glossary, comments and data do not
   settle. You must ask about each of these unless the glossary or a comment answers it:
   - every coded column (short codes or small integers) whose value meanings are not documented;
   - every amount or quantity without a documented unit or currency;
   - every implicit relationship you inferred in step 3;
   - every cryptic column name you cannot expand with certainty;
   - the table's purpose, if it looks like staging, import, audit or temporary data.
   Put your best guess in the guess field. A clear name such as email or created_at needs no question.
5. Finish by calling submit_doc. description: 2 to 4 sentences on the table's purpose, what one row is,
   and its relationships. One column entry per column: one or two sentences on meaning, unit and code
   meanings. Use glossary answers as facts; mark anything still unanswered as (unconfirmed).
   No tables, lists or process notes.`

type docArgs struct {
	Description string            `json:"description" jsonschema:"2 to 4 sentences: purpose, what one row is, relationships"`
	Columns     []store.ColumnDoc `json:"columns" jsonschema:"one entry per column of the table, with name and description"`
}

type submitResult struct {
	Status string `json:"status"`
}

// submitTool ends the run with its arguments, as JSON under outputKey, as the agent's output.
// Used instead of OutputSchema: with response_format set, the LLM answered without calling any tool.
func submitTool[T any](name, desc string) (tool.Tool, error) {
	return functiontool.New(functiontool.Config{Name: name, Description: desc}, func(ctx agent.Context, a T) (submitResult, error) {
		b, err := json.Marshal(a)
		if err != nil {
			return submitResult{}, err
		}
		act := ctx.Actions()
		if act.StateDelta == nil {
			act.StateDelta = map[string]any{}
		}
		act.StateDelta[outputKey] = string(b)
		act.SkipSummarization = true
		return submitResult{Status: "submitted"}, nil
	})
}

// NewDescriber documents one table (state key "table") and raises ambiguities through ask_human.
func NewDescriber(llm model.LLM, t *Tools) (agent.Agent, error) {
	tools, err := t.All()
	if err != nil {
		return nil, err
	}
	ask, err := t.AskHuman()
	if err != nil {
		return nil, err
	}
	submit, err := submitTool[docArgs]("submit_doc", "Submits the finished table documentation. Call it once, last, after exploring and asking questions.")
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{
		Name:        "describer",
		Description: "Documents one source table and records questions for a human where the data is ambiguous.",
		Model:       llm,
		Instruction: describerInstruction,
		Tools:       append(tools, ask, submit),
	})
}

// Describe runs the describer on one table and stores its doc with status described. Questions from
// the previous run are dropped first (answered ones are in the glossary, which the agent reads).
func Describe(ctx context.Context, describer agent.Agent, st *store.Store, table string) error {
	t, err := st.Table(ctx, table)
	if err != nil {
		return err
	}
	if err := st.ResetQuestions(ctx, table); err != nil {
		return err
	}
	out, err := run(ctx, describer, "describe", table, map[string]any{"table": table}, "Describe the table "+table+".")
	if err != nil {
		return err
	}
	var doc store.TableDoc
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return fmt.Errorf("describer output is not the expected JSON: %w", err)
	}
	doc.Columns = alignColumns(t.Info.Columns, doc.Columns)
	return st.SaveDescription(ctx, table, doc)
}

// alignColumns returns one doc entry per real column, in table order; unknown names from the agent are dropped.
func alignColumns(cols []store.Column, got []store.ColumnDoc) []store.ColumnDoc {
	byName := map[string]string{}
	for _, c := range got {
		byName[strings.ToLower(c.Name)] = c.Description
	}
	out := make([]store.ColumnDoc, len(cols))
	for i, c := range cols {
		out[i] = store.ColumnDoc{Name: c.Name, Description: byName[strings.ToLower(c.Name)]}
	}
	return out
}

// run executes a pipeline agent once in a fresh in-memory session and returns its output (the
// outputKey state value). One root span wraps the run, so it is one Langfuse trace grouped by table.
func run(ctx context.Context, a agent.Agent, phase, table string, state map[string]any, msg string) (string, error) {
	name := phase + " " + table
	ctx, span := otel.Tracer("ingest").Start(ctx, name, trace.WithAttributes(
		attribute.String("langfuse.trace.name", name),
		attribute.String("langfuse.session.id", table),
		attribute.StringSlice("langfuse.trace.tags", []string{phase}),
		attribute.String("langfuse.trace.input", msg),
	))
	defer span.End()
	out, err := runAgent(ctx, a, state, msg)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return "", err
	}
	span.SetAttributes(attribute.String("langfuse.trace.output", out))
	return out, nil
}

func runAgent(ctx context.Context, a agent.Agent, state map[string]any, msg string) (string, error) {
	r, err := runner.New(runner.Config{AppName: "ingest", Agent: a, SessionService: session.InMemoryService(), AutoCreateSession: true})
	if err != nil {
		return "", err
	}
	var out string
	for ev, err := range r.Run(ctx, "pipeline", "run", genai.NewContentFromText(msg, genai.RoleUser), agent.RunConfig{}, runner.WithStateDelta(state)) {
		if err != nil {
			return "", err
		}
		if v, ok := ev.Actions.StateDelta[outputKey].(string); ok {
			out = v
		}
	}
	if out == "" {
		return "", errors.New(a.Name() + " finished without output")
	}
	return out, nil
}
