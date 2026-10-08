package sqlingest

import (
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
)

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
