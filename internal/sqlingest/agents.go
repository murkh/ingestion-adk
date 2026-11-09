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

	"github.com/google/uuid"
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

const (
	failsKey       = "temp:submit_fails" // failed submit checks in this run
	maxSubmitFails = 5
)

// No curly braces in instructions: ADK treats them as state placeholders.
const explorerInstruction = `You answer questions about a PostgreSQL source database using your tools.
Ground every statement in tool results: list_tables to see what exists, describe_table for columns, keys,
comments, low-cardinality values, sample rows and glossary, column_profile for data, run_sql to test queries.
Never guess the meaning of codes, units or relationships; if the data does not settle it, say so.
Only included tables are available; if a tool refuses a table, tell the user it is excluded or unknown.
When run_sql returns an error, fix the query and retry.`

// NewExplorer is a chat agent over the source-DB tools, for exercising them from the ADK web UI.
func NewExplorer(llm model.LLM, t *Tools) (agent.Agent, error) {
	tools, err := t.Select("list_tables", "describe_table", "column_profile", "run_sql")
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{
		Name:        "explorer",
		Description: "Answers questions about the source database through read-only tools.",
		Model:       llm,
		Instruction: explorerInstruction,
		Tools:       tools,

		BeforeModelCallbacks: []llmagent.BeforeModelCallback{pruneRequest, budgetRequest},
	})
}

const assistantInstruction = `You answer users' questions about a business from two sources: its PostgreSQL
database (through read-only SQL) and its ingested documents (policies, procedures, manuals).

1. The user's message may start with a <context> block: tables, approved question→SQL examples and document
   chunks already retrieved for the question. Use it first. Call search_knowledge (hits are table and column
   descriptions, coded values, qa_pair examples with SQL in metadata.sql, and doc_chunk chunks) only when there
   is no context block or it lacks what you need; search again with other wording or a kind filter if needed.
2. Questions about data (counts, totals, lists, statuses, dates), in this order:
   - If a qa_pair hit asks the same or nearly the same question, start from its SQL and adapt it.
   - If the hits name the table(s) and the columns and code values you need, call run_sql directly.
   - Call describe_table only for exact column names, types, code values or glossary answers the hits do not
     give. Call list_tables only if search_knowledge found no relevant table. Never guess what a code or unit means.
   - run_sql shows you a preview of at most 20 rows, so aggregate in SQL (count, sum, group by) rather than
     counting rows yourself. If it errors, fix the query and retry.
   - Never write LIMIT unless the user asked for a number of rows ("top 5"): the SQL you show is the full
     answer to a list question, and the preview cap is applied for you. A truncated result carries
     total_rows: report that number, without running another query for it.
   - "Which", "list" and "show" questions want the rows, never a lone COUNT(*): select identifying columns plus every
     column the question mentions. A question in several parts ("how many X, and how many of those Y") is
     answered by one query that returns every part.
   - Filter on a column only when the question names it or the column's description says the filter is implied
     (a soft-delete or "is current" marker: keep the live rows unless the question asks for the others). A column
     whose description or value list shows one value for every row never needs a filter. Beyond that, never add
     status, date or type filters the question did not name, and never invent code literals: take them from the
     context, describe_table or column_profile. Table and column descriptions settle which column a business term
     maps to; follow them over column-name similarity.
   - When mixing measures from different child tables, aggregate each in its own CTE at the target grain, then
     join; never SUM across two one-to-many joins.
   - Answer with the result in plain words, then show the SQL that answers the question in a markdown sql code block.
3. Questions about policies or procedures: answer from doc_chunk hits only, and cite each source and heading used.
4. If a question needs both, use both.
5. If neither the data nor the documents settle the question, say so plainly. Never invent numbers, codes,
   units or policies. If a tool refuses a table, tell the user it is excluded or unknown.`

// NewAssistant is the user-facing chat agent: knowledge search plus the read-only source-DB tools.
func NewAssistant(llm model.LLM, t *Tools) (agent.Agent, error) {
	tools, err := t.Select("search_knowledge", "list_tables", "describe_table", "column_profile", "run_sql")
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{
		Name:                  "assistant",
		Description:           "Answers user questions from the database (via SQL) and the ingested documents.",
		Model:                 llm,
		Instruction:           assistantInstruction,
		Tools:                 tools,
		BeforeModelCallbacks:  []llmagent.BeforeModelCallback{limitTurns, t.seedContext, pruneRequest, budgetRequest},
		AfterModelCallbacks:   []llmagent.AfterModelCallback{textToolCalls},
		OnModelErrorCallbacks: []llmagent.OnModelErrorCallback{retryBadArgs(llm)},
		GenerateContentConfig: &genai.GenerateContentConfig{Temperature: genai.Ptr(float32(0))},
	})
}

// maxTurns caps the assistant's model calls per user message.
const maxTurns = 10

// limitTurns fails the invocation instead of making model call maxTurns+1.
func limitTurns(ctx agent.Context, _ *model.LLMRequest) (*model.LLMResponse, error) {
	key := "temp:turns:" + ctx.InvocationID()
	n := 0
	v, err := ctx.State().Get(key)
	switch {
	case errors.Is(err, session.ErrStateKeyNotExist):
	case err != nil:
		return nil, err
	default:
		n = v.(int)
	}
	if n >= maxTurns {
		return nil, fmt.Errorf("turn limit: %d model calls without a final answer", maxTurns)
	}
	return nil, ctx.State().Set(key, n+1)
}

// Some models (Qwen through Bedrock) sometimes write a tool call as text instead of a tool_calls entry:
// <function=name> <parameter=key> value </parameter> ... </function>
var (
	textCall  = regexp.MustCompile(`(?s)<function=([\w-]+)>(.*?)</function>`)
	textParam = regexp.MustCompile(`(?s)<parameter=([\w-]+)>(.*?)</parameter>`)
)

// textToolCalls is an AfterModelCallback that turns text-form tool calls into function calls, so the agent
// runs the tool instead of ending the turn with the call as its answer. Text before the first call is kept.
func textToolCalls(_ agent.Context, resp *model.LLMResponse, err error) (*model.LLMResponse, error) {
	if err != nil || resp == nil || resp.Content == nil {
		return nil, nil
	}
	var text strings.Builder
	for _, p := range resp.Content.Parts {
		if p.FunctionCall != nil {
			return nil, nil
		}
		if !p.Thought {
			text.WriteString(p.Text)
		}
	}
	s := text.String()
	loc := textCall.FindAllStringSubmatchIndex(s, -1)
	if loc == nil {
		return nil, nil
	}
	var parts []*genai.Part
	if pre := strings.TrimSpace(s[:loc[0][0]]); pre != "" {
		parts = append(parts, genai.NewPartFromText(pre))
	}
	for _, m := range loc {
		args := map[string]any{}
		for _, p := range textParam.FindAllStringSubmatch(s[m[4]:m[5]], -1) {
			v := strings.TrimSpace(p[2])
			var typed any // numbers and booleans keep their type; anything else is a string
			if json.Unmarshal([]byte(v), &typed) == nil && typed != nil {
				if _, isObj := typed.(map[string]any); !isObj {
					args[p[1]] = typed
					continue
				}
			}
			args[p[1]] = v
		}
		parts = append(parts, &genai.Part{FunctionCall: &genai.FunctionCall{ID: "call_" + uuid.NewString(), Name: s[m[2]:m[3]], Args: args}})
	}
	out := *resp
	out.Content = &genai.Content{Role: resp.Content.Role, Parts: parts}
	return &out, nil
}

// retryBadArgs is an OnModelErrorCallback: when the model's tool-call arguments are not valid JSON, it calls
// the model once more with the same request (the malformed output is sampling noise, not a request problem).
// ponytail: matches the error text because the adapter's sentinel error is in an internal package.
func retryBadArgs(llm model.LLM) llmagent.OnModelErrorCallback {
	return func(ctx agent.Context, req *model.LLMRequest, err error) (*model.LLMResponse, error) {
		if !strings.Contains(err.Error(), "parse function call args") {
			return nil, nil
		}
		var last *model.LLMResponse
		for resp, err := range llm.GenerateContent(ctx, req, false) {
			if err != nil {
				return nil, err
			}
			last = resp
		}
		return last, nil
	}
}

// The only placeholder is the table, from session state; its schema, samples and glossary come in the user message.
const describerInstruction = `You document one table of a PostgreSQL source database for a text-to-SQL system.
Table to describe: {table?}
If no table is named above, ask the user which table to describe.

The user message gives the table's schema (columns, types, keys, coded values, comments), sample rows, glossary
entries and a list of the other tables. Glossary entries are human answers to earlier questions: treat them as
facts, use them in your descriptions, and never ask again about anything they settle.

Work in this order. Do not write the final answer until steps 1 and 2 are done.
1. Probe with run_sql. For every column that looks like a reference to another table (names like x_id,
   cust_id, ref_...) but has no declared foreign key, count how many of its distinct values match the
   other table's key, e.g. SELECT count(DISTINCT o.cust_id), count(DISTINCT c.id) FROM public.orders o
   LEFT JOIN public.customers c ON c.id = o.cust_id. Use column_profile only for columns whose meaning the
   given values and samples leave unclear.
2. Call ask_human, once per open point, for every point that the glossary, comments and data do not
   settle. You must ask about each of these unless the glossary or a comment answers it:
   - every coded column (short codes or small integers) whose value meanings are not documented;
   - every amount or quantity without a documented unit or currency;
   - every implicit relationship you inferred in step 1;
   - every cryptic column name you cannot expand with certainty;
   - the table's purpose, if it looks like staging, import, audit or temporary data.
   Put your best guess in the guess field. A clear name such as email or created_at needs no question.
3. Finish by calling submit_doc. description: 2 to 4 sentences on the table's purpose, what one row is,
   and its relationships. One column entry per column: one or two sentences on meaning, unit and code
   meanings. The value list carries row counts: a column with one value for every row is a constant, so say
   so and that filtering on it changes nothing; for a flag that is false on few rows, say what those rows are
   and whether queries should exclude them by default. Use glossary answers as facts; mark anything still
   unanswered as (unconfirmed).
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
// A non-nil check runs first; its error goes back to the agent and the run continues, so it can fix and resubmit.
func submitTool[T any](name, desc string, check func(context.Context, T) error) (tool.Tool, error) {
	return functiontool.New(functiontool.Config{Name: name, Description: desc}, func(ctx agent.Context, a T) (submitResult, error) {
		if check != nil {
			if err := check(ctx, a); err != nil {
				// A failed check goes back to the agent; after maxSubmitFails the run ends without output.
				n, _ := ctx.State().Get(failsKey)
				fails, _ := n.(int)
				fails++
				if err := ctx.State().Set(failsKey, fails); err != nil {
					return submitResult{}, err
				}
				if fails >= maxSubmitFails {
					ctx.Actions().SkipSummarization = true
				}
				return submitResult{}, err
			}
		}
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
	tools, err := t.Select("column_profile", "run_sql", "ask_human")
	if err != nil {
		return nil, err
	}
	submit, err := submitTool[docArgs]("submit_doc", "Submits the finished table documentation. Call it once, last, after exploring and asking questions.", nil)
	if err != nil {
		return nil, err
	}
	return llmagent.New(llmagent.Config{
		Name:        "describer",
		Description: "Documents one source table and records questions for a human where the data is ambiguous.",
		Model:       llm,
		Instruction: describerInstruction,
		Tools:       append(tools, submit),

		BeforeModelCallbacks: []llmagent.BeforeModelCallback{budgetRequest},
	})
}

// Describe runs the describer on one table and stores its doc with status described. Questions from
// the previous run are dropped first (answered ones are in the glossary, which the prompt includes).
// The prompt carries the table's schema, samples and glossary (no earlier doc) and the other tables' summaries.
func Describe(ctx context.Context, describer agent.Agent, st *store.Store, table string) error {
	t, err := st.Table(ctx, table)
	if err != nil {
		return err
	}
	if err := st.ResetQuestions(ctx, table); err != nil {
		return err
	}
	schema, err := tableContext(ctx, st, t.Info, nil)
	if err != nil {
		return err
	}
	others, err := includedTables(ctx, st)
	if err != nil {
		return err
	}
	var list []string
	for _, n := range slices.Sorted(maps.Keys(others)) {
		if n != table {
			list = append(list, n+": "+summary(others[n]))
		}
	}
	msg := fmt.Sprintf("Describe the table %s.\n\n<table>\n%s\n</table>\n\n<other_tables>\n%s\n</other_tables>", table, schema, strings.Join(list, "\n"))
	out, err := run(ctx, describer, "describe", table, map[string]any{"table": table}, msg)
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
// outputKey state value). One root span wraps the run, so it is one Phoenix trace grouped by table.
func run(ctx context.Context, a agent.Agent, phase, table string, state map[string]any, msg string) (string, error) {
	name := phase + " " + table
	ctx, span := otel.Tracer("ingest").Start(ctx, name, trace.WithAttributes(
		attribute.String("openinference.span.kind", "CHAIN"),
		attribute.String("session.id", table),
		attribute.StringSlice("tag.tags", []string{phase}),
		attribute.String("input.value", msg),
	))
	defer span.End()
	out, err := runAgent(ctx, a, state, msg)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return "", err
	}
	span.SetAttributes(attribute.String("output.value", out))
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
