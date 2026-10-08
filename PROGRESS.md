# Progress

## Status
- **Current phase:** 3. Description agent + HITL
- **State:** awaiting validation
- **Last updated:** 2026-10-08

## Phases

### Phase 1: Foundation and connectivity
Tasks:
- [x] `go.mod` (Go 1.26.6, `google.golang.org/adk/v2` v2.5.0)
- [x] docker-compose:
  - pgvector `0.8.1-pg17` (DBs `source` + `vectors`)
  - TEI `cpu-1.9.4` on :8081
  - Langfuse `4.54.0` stack on :3000, bootstrapped headless
- [x] Demo source DB seeded with deliberate ambiguities (`stat_cd`, `amt`, FK-less `cust_id`, `rgn`, `chnl`, `stg_orders_import`), plus the read-only role `source_ro`
- [x] `internal/store`: schema (dim probed from the model), embedder (openai-go → TEI), `ReplaceSource`, `Search`, `Health`
- [x] `cmd/server`: launcher wiring (`web api webui review`) plus the `ping` agent (tool + OutputSchema)
- [x] `/review/` home page (Gin): DB status, embed model/dim, LLM model, Langfuse link
- [x] `go vet ./... && go test ./...` passes. The store round-trip test ran against the live stack.

Checked by Claude (not a substitute for your validation):
- TEI returns 384 dims.
- Langfuse health is OK.
- `source_ro` cannot INSERT.
- `/review/`, `/ui/` and `/api/list-apps` → `["ping"]` all serve.
- A `ping` run with a placeholder key shows up in Langfuse as `invoke_agent ping` → `generate_content` with the prompt captured. No real LLM was available, so the reply/output side is unverified.

User validates:
- [x] `docker compose up -d` brings all services up
- [x] TEI on :8081 returns 384-dim vectors
- [x] `/ui/`: chat with `ping` through your LLM endpoint returns JSON `{reply, server_time}` after a `get_server_time` tool call
- [x] `/review/` shows health, and the `rag.*` tables exist
- [x] Langfuse (:3000) shows the `ping` trace: agent → LLM → tool spans, token usage, prompt **and completion**

Validated by user: 2026-10-08
Notes:

### Phase 2: Introspection + agent tools
Tasks:
- [x] `sqlingest.Introspect(schema)`: tables, columns, types, nullability, defaults, comments, PK/FK, 5 sample rows, every distinct value of low-cardinality (≤50) columns. Fails with "run ANALYZE" if a table has no stats.
- [x] `rag.tables` upsert keeps `included`, `doc`, `qa_pairs`, `status`
- [x] `/review/tables` page: list, "Run introspection" form, include/exclude toggle. `/review/tables/{name}` page: info view.
- [x] `tools.go`: `runReadOnly`, plus `list_tables`, `describe_table`, `sample_rows`, `column_profile`, `run_sql`
- [x] `explorer` agent (root in `/ui/`; `ping` still listed)
- [x] `go vet ./... && go test ./...` passes. The `sqlingest` DB test ran against the live source DB.

Checked by Claude (not a substitute for your validation):
- Introspection lists 5 tables. `orders.stat_cd` = 1/2/3/9 with counts. `orders` has no FK; `order_items` has 2.
- Exclude/include toggle works. Unknown table → 404. Bad schema → error shown on the page.
- `explorer` via `/api/run`: answered the stat_cd question using `list_tables` → `describe_table`. With `stg_orders_import` excluded, `run_sql` returned `query uses tables that are excluded or unknown`, and a `DELETE` returned `only a single read-only SELECT or WITH query is allowed`.
- `stg_orders_import` was set back to included after the check.

User validates:
- [x] `/review/tables` → Run introspection: the catalog matches the seed DB (5 tables, comments, PK/FK, low-card values such as `stat_cd`, `rgn`, `chnl`)
- [x] Excluding `stg_orders_import` works and survives re-introspection
- [x] `/ui/` → `explorer`: "what values does orders.stat_cd have?" is answered through tool calls visible in the event view
- [x] Write SQL and SQL against an excluded table are refused (ask explorer to `run_sql` them verbatim)

Validated by user:
Notes:

### Phase 3: Description agent + HITL
Tasks:
- [x] Tools `get_glossary(scope)` and `ask_human(table, column, question, guess)`. `ask_human` appends to `rag.tables.doc.questions` without blocking. It is given only to `describer`; `explorer` gets `get_glossary`.
- [x] `describer` agent: `{table?}` from state, everything else via tools. It must probe joins and call `ask_human` for undocumented codes, units/currency, implicit relationships, cryptic names and staging-like purpose. It ends by calling `submit_doc`.
- [x] `sqlingest.Describe`: drops the previous questions, runs the agent in one root span (`describe <table>`, session = table, tag `describe`), aligns column docs to the real columns, stores the doc and sets status `described`
- [x] Table page: Describe/Regenerate, editable description and column descriptions, one answer box per question, glossary list, Save (answers → `rag.glossary`), Approve (blocked while any question is unanswered or a run is in progress)
- [x] Tables page: "Describe all pending" (included + status `new`) runs in the background, 4 at a time. Running/failed state is shown on refresh.
- [x] `go vet ./... && go test ./...` passes. The new store test (questions survive a run; glossary scoping) ran against the live DB.

Checked by Claude (not a substitute for your validation):
- `public.orders` run (GLM-4.7): one Langfuse trace `describe public.orders` (session `public.orders`) containing `get_glossary`, `describe_table`, `list_tables`, 4× `column_profile`, 2× `run_sql`, `sample_rows`, 3× `ask_human` and `submit_doc`
- It raised questions for `stat_cd`, `chnl` and `amt`. It verified `cust_id` against `customers` with `run_sql` (all match) and did not ask about it.
- Approve was refused with unanswered questions and with one answer blank. After all answers were saved, the glossary held 3 entries. Regenerate wrote them into the column docs as "(confirmed by glossary)", asked no new questions, and Approve then went through.
- Test answers and the doc were wiped afterwards. All tables are back to `new`.

User validates:
- [x] `/review/tables` → Describe all pending: questions are raised for the seeded ambiguities (`stat_cd`, `chnl`, `amt`, `rgn`, FK-less `cust_id` if not provable, `stg_orders_import` purpose)
- [x] Answer, Save, then Regenerate: answers appear in the regenerated docs and are not asked again
- [x] Approve is blocked while a question is unanswered, and works once all are answered
- [x] Langfuse: each describe run is one trace (session = table) showing the agent's tool calls

Validated by user:
Notes:

### Phase 4: Q→SQL generation, validation, repair
- [ ] not started

### Phase 5: Load SQL knowledge + search tester
- [ ] not started

### Phase 6: Unstructured documents
- [ ] not started

## Decision log
- **2026-10-08: OutputSchema with openaimodel (deviation).** adk-go injects the `set_model_response` tool only for Gemini models. With `openaimodel`, `OutputSchema` is sent as `response_format` json_schema alongside the tools. The LLM endpoint must support tools + `response_format` together, and `OutputKey` stores the raw JSON string, which we `json.Unmarshal`.
- **2026-10-08: OTLP traces only.** We use `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` instead of the generic `OTEL_EXPORTER_OTLP_ENDPOINT`. ADK builds a log exporter from the generic var, and Langfuse has no OTLP logs endpoint (it returned 404). The `Basic%20…` header encoding works.
- **2026-10-08: Langfuse v4 API.** v4 runs in events-only mode, so `/api/public/traces` is unavailable. Use `/api/public/v2/observations`. ADK's `gen_ai.input.messages` is mapped to the generation input; output mapping is still unconfirmed.
- **2026-10-08: Seed file location.** The seed lives at `docker/initdb/seed/source-seed.sql`, not `docker/source-seed.sql`, so the initdb script can reach it inside the mounted directory.
- **2026-10-08: `.env` loading.** A ~15-line loader in `main.go` (no godotenv). Values are literal: no quotes, no expansion. Real env vars win.
- **2026-10-08: Low-cardinality values (deviation).** `pg_stats.n_distinct` selects the candidate columns, and an exact `GROUP BY` query reads their values and counts. The plan used `most_common_vals`, but the MCV list can omit rare values, and Phase 5 embeds one record per value.
- **2026-10-08: Missing stats check.** A table counts as unanalyzed when `pg_class.reltuples < 0`. An analyzed empty table is fine.
- **2026-10-08: Table scope in `run_sql`.** `EXPLAIN (VERBOSE, FORMAT JSON)` lists every relation the query scans, and anything not included is refused. This is a relevance filter, not a security boundary: functions such as `query_to_xml` can reach other tables. The boundary is still the `source_ro` role plus the read-only transaction.
- **2026-10-08: `run_sql` mechanics.** The query is wrapped as `SELECT * FROM (…) q LIMIT 21` on the extended protocol, which rules out multiple statements. Results are read in text format, so values look like psql output. Error positions are shifted back to the agent's own SQL.
- **2026-10-08: `get_glossary` and `ask_human` moved to Phase 3.** They only make sense once the describer and the glossary UI exist.
- **2026-10-08: Submit tool instead of OutputSchema for pipeline agents (deviation).** With OutputSchema (`response_format` json_schema), GLM-4.7 answered at once without calling any tool and invented a table. The describer now ends by calling `submit_doc`. The tool writes its args as JSON to state `output` and sets `SkipSummarization`, which ends the run. Phase 4 agents use the same `submitTool[T]`. Pipeline agents now need tool calling only; `ping` still uses OutputSchema.
- **2026-10-08: Questions come only from `ask_human` (deviation).** The TableDoc output has no `questions[]`, so questions are never duplicated. `ask_human` also takes `table`, because the tool is not tied to a session. Each run drops the previous questions; answered ones are kept in the glossary, which the agent reads first.
- **2026-10-08: Glossary keys.** scope = `schema.table` or `schema.table.column`, term = the question, meaning = the answer. `get_glossary(table)` returns the table's entries plus its columns' entries; `get_glossary(table.column)` returns the column's entries plus the table's. There are no global entries yet because nothing creates them.
- **2026-10-08: Agent types live in `store`.** `TableInfo` and related types are in `store`, so both `sqlingest` and `review` use them without JSON round-trips.

- **2026-10-08: Real source DB `wms3pl` added.** `gyco_tenant_wms3pl.sql` (pg_dump 16) was restored into DB `wms3pl` in the pgvector container, with its own vector DB `vectors_wms`. `source_ro` has SELECT on `public` only, so `oldpipe` (old pipeline artifacts, including 563 golden queries) stays hidden from the agents. ANALYZE has been run. It has 24 tables, 0 declared FKs and 0 comments. Introspection works (24 tables, 2.3s). Switch by setting `SOURCE_DATABASE_URL=postgres://source_ro:source_ro@localhost:5432/wms3pl` and `VECTOR_DATABASE_URL=postgres://postgres:postgres@localhost:5432/vectors_wms`. The restore is manual and not in initdb, so `docker compose down -v` wipes it.

## Open questions / blockers
- `wms3pl` looks like real tenant data. Describing it sends sample rows and values to the Bedrock LLM and stores them in local Langfuse. Confirm that is allowed before running the describer on it.
- Re-introspection does not remove `rag.tables` rows for tables dropped from the source. Delete those by hand for now.
- Docker Desktop has about 8 GB RAM, below Langfuse's recommended 16 GiB. It runs for now; raise it if Langfuse or ClickHouse get OOM-killed.
