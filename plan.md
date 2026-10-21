# Assistant token/turn reduction — hybrid of Plan G + Plan C

## Context
The chat `assistant` ([internal/sqlingest/agents.go:71](internal/sqlingest/agents.go#L71)) spends turn 1 on a mandatory
`search_knowledge` call, then re-reads verbose JSON tool results (`describe_table` = full `store.TableInfo` with
samples/values; `list_tables` = every column name) on every later model call. In multi-turn chats every earlier tool
result is re-sent too. Two plans were reviewed (plang.md, planc.md). Decision: take Plan C's measure-first spine and
Plan G's mechanics, reuse retrieval that already exists, skip the rest.
Goal: fewer tool calls and fewer tokens per model call at equal-or-better result accuracy, proven by an eval run.

Decided with user:
- Charts: deferred (neither G Ph4 nor C Ph6).
- Tool slimming: assistant-only variants. describer / qa_generator / sql_repair / explorer keep `t.All()` untouched.

Codebase facts this plan relies on:
- LLM = ADK v2.5.0 `openaimodel` Chat Completions -> qwen3-coder. `openaimodel` fills `LLMResponse.UsageMetadata`
  (`convertUsage`, adk model/openaimodel/internal/completions/model.go:198), so tokens are countable from events.
- Retrieval already exists: `store.Search(ctx, store.QueryPrefix+q, kinds, k)` over `rag.embeddings`
  kinds table/column/value/qa_pair/doc_chunk ([store.go:164](internal/store/store.go#L164)); approved Q→SQL pairs are the golden queries.
- `assistantInstruction` is static (no `{}` placeholders) — keep it that way for provider prefix caching.
- Callbacks: `llmagent.Config.BeforeModelCallbacks` / `BeforeAgentCallbacks` exist in adk v2.5.0; confirm exact ctx type before coding.
- ADK v2.5.0 has built-in history compaction: `launcher.Config.Compaction *compaction.Config` (also `runner.Config.Compaction`);
  LLM-summarises old turns (sliding window + tail retention). See adk `examples/compaction/main.go`.
- Runs/checks against wms3pl + vectors_wms (memory rule), never demo DBs.
- Floor: a covered question needs ≥ 2 model calls (write SQL, answer). After pre-seeding, savings come from per-call size.

## Steps (in order; eval re-run after each step)

### 1. Eval harness (baseline first, before any agent change)
- `eval/questions.jsonl`: start with ~15 rows `{id, question, expected_sql, tags}`; grow only if results are close to baseline.
  Questions human-paraphrased from approved qa_pairs (not verbatim) plus a few join/aggregate/doc questions.
  Add 3–4 multi-turn conversations (`turns: [...]`, follow-ups referencing earlier answers) for step 5.
- `cmd/eval/main.go`: build the same deps as [cmd/server/main.go](cmd/server/main.go) (reuse `loadDotEnv`/`mustEnv` pattern),
  run `NewAssistant` per question/conversation in a fresh in-memory session (shape of `runAgent`, [agents.go:221](internal/sqlingest/agents.go#L221)).
  Record from events: prompt / completion / cached tokens (sum `UsageMetadata`), tool-call count + names, model-call count,
  latency, last successful `run_sql` SQL. Pass = result of last SQL equals result of `expected_sql` (both via `runReadOnly`,
  order-insensitive). Print medians, pass rate per tag, and per-tool fire rate. Write JSONL to `eval-out/` (already gitignored).
- Check prefix caching: report whether `UsageMetadata` shows cached prompt tokens on qwen server. If zero, note whether the
  server can enable it (e.g. vLLM `--enable-prefix-caching`) — infra note for the owner, no code.
- Verify: baseline run completes; fill baseline row in the results log.

### 2. Compact schema renderer (Plan G Ph1)
- New `internal/sqlingest/schema.go`: `renderTable(info store.TableInfo, doc *store.TableDoc) string`:
  ```
  wms.orders (~2.1M rows) — <doc.Description or info.Comment>
  - id (bigint, PK)
  - cust_id (int, FK -> wms.customers.id) — <column desc>
  - status (text) [Values: 'A', 'C', 'X'] — <column desc>
  ```
  Sources: `info.Columns/PrimaryKey/ForeignKeys`, low-card `Column.Values` in TableInfo, descriptions from `rag.tables.doc`.
  Truncate values/descriptions > 50 chars. No samples.
- One assert-based `_test.go` case on a fixed `TableInfo` fixture (format + truncation).

### 3. Pre-seeded context (Plan G Ph2 = Plan C Ph1 prompt assembly + Ph2 hints)
- `BeforeModelCallback` on the assistant only, in `schema.go`:
  - Find latest user-role text in `req.Contents`. Compute card once per invocation (cache under a `temp:` state key), then
    prepend it as a text part to that user content in the request (request-only; never written to session or Instruction).
  - Card = one `store.Search` call over all kinds, k≈20:
    - `<schema>`: distinct tables from table/column/value hits (metadata.table), top ~5 + one FK hop via `info.ForeignKeys`
      if in scope; rendered with `renderTable`.
    - `<examples>`: top ≤3 qa_pair hits under a distance threshold: `Q: … / SQL: …` (metadata.sql).
    - `<documents>`: top ≤3 doc_chunk hits with source + heading.
  - Budget guard: cap card at ~2,500 tokens (bytes/4); drop lowest-ranked tables first, never examples.
    `// ponytail:` note: bytes/4 estimate, calibrate against UsageMetadata if card size matters.
- Rewrite step 1 of `assistantInstruction` (static text): context block in the user message comes first; if tables/columns
  needed are present, call run_sql directly; use search_knowledge / describe_table / list_tables only for what is missing.
- Verify: eval — median tool calls and tokens drop; pass rate ≥ baseline; trace shows run_sql as first tool call for covered questions.

### 4. Assistant-only tool set — trim, then slim if still firing
- In [tools.go](internal/sqlingest/tools.go), add `(t *Tools) Chat() ([]tool.Tool, error)` used only by `NewAssistant`
  (`All()` unchanged). Same tool names so traces/prompts stay stable.
- Always: `describe_table` returns `renderTable` text instead of full `TableInfo` JSON (renderer already exists).
- Trim: from step-3 eval per-tool fire rate, drop any tool firing in < ~5% of questions (likely `column_profile`,
  `sample_rows`; card already has low-card values). Every declaration is billed on every model call.
- Slim only tools that stay AND still fire often:
  - `list_tables`: `name (~rows) — comment/description`, one line each, no columns.
  - `sample_rows` (if kept): requires `columns []string`, default limit 5, max 10, cells truncated at 50 chars; reuse
    `runReadOnly` with identifier-sanitized columns validated against `info.Columns`.
  - `column_profile`, `run_sql`, `get_glossary`, `search_knowledge`: reuse existing handlers unchanged.
- Verify: eval pass rate ≥ step 3 (watch join/aggregate tags); `go test ./...` green (pipeline agents untouched).

### 5. History size: old tool output + failed SQL
- Multi-turn: earlier turns' tool results (row dumps, schema text) are re-sent on every call. Two options, pick by eval on
  the multi-turn conversations:
  a. ADK built-in: set `Compaction` on `launcher.Config` in [cmd/server/main.go](cmd/server/main.go) (config only; costs
     LLM summary calls; applies to every agent served by the launcher — check that is acceptable).
  b. Deterministic `BeforeModelCallback` on the assistant: for contents before the latest user message, replace function
     responses with a one-line stub (keep final answers + executed SQL). No extra LLM call. Request-only edit.
  Prefer (b) unless (a) is measurably cheaper overall with equal pass rate.
- Failed SQL: in the same callback, after a later run_sql success, replace earlier failed run_sql call/response pairs with
  `[failed SQL attempt pruned]` — only if step-4 eval shows ≥1 run_sql error in a material share of questions.

## Skipped (and why)
Charts (user deferred). Plan C router, answer cache, golden exact-match shortcut, tool-result cache (session-scoped, little
repeat), per-phase flag framework (A/B via eval before/after is enough), Mantle/Claude `cache_control` (wrong stack),
new `schema_index`/`golden_queries` tables (rag.embeddings already is that). Plan G 2000-row result cache (only needed for charts).
`run_sql` safety envelope unchanged: read-only, 5s, 20 rows.

## Critical files
- [internal/sqlingest/agents.go](internal/sqlingest/agents.go) — `NewAssistant`, `assistantInstruction`
- [internal/sqlingest/tools.go](internal/sqlingest/tools.go) — new `Chat()`; reuse `scope`, `lookup`, `runReadOnly`, `readOnly`
- `internal/sqlingest/schema.go` (new) — `renderTable`, seeding + history-pruning callbacks
- `cmd/eval/main.go`, `eval/questions.jsonl` (new)
- [cmd/server/main.go](cmd/server/main.go) — only if step 5 option (a)
- Reuse: `store.Search`, `store.QueryPrefix`, `store.Tables`/`Table`, `store.Glossary`

## Verification
- `go build ./... && go test ./...` after each step.
- `go run ./cmd/eval` against wms3pl after steps 1, 3, 4, 5; append a row below.
- Fallback check: one eval question whose table is deliberately not retrievable → agent recovers via list_tables/describe_table.
- Spot-check one question in ADK web UI (`go run ./cmd/server web api webui review`) + its Langfuse trace.
- No commits unless the user asks.

## Results log
| Step | Tokens/q (median) | Cached tokens | Tool calls (median) | Model calls (median) | Pass rate | p50 latency |
|---|---|---|---|---|---|---|
| Baseline | | | | | | |

## Eval reporting (2026-10-21)

- Summary prints two blocks: `full:` (all cases) and `clean (excludes N ambiguous cases):` (no `ambiguous` tag).
- Full set = regression gate for token-reduction steps: pass must be >= baseline.
- Clean set = absolute accuracy and model comparison.
- Verdicts: pass = row F1 == 1 against gold or any alt_sql; near = ColF1 >= 0.9, no missing key column, F1 < 1; fail otherwise.
- `missing key columns` now means no pred column shares a value with that gold column.
- Known noise: single-run, no variance measured yet (card-s234 31/67 vs gptoss-s234 33/67, same model/suite, differs by 2).
- Offline adjudication in eval-out/adjudicate/ is for triaging new failures, never in the scoring loop.
- Convention "active" = status column = 'active' AND active_flag; the 68 status+flag golds and the agent instruction share it.
