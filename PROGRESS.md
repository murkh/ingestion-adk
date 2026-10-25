# Progress

## Status
- **Current phase:** 7. User-facing chat agent (Phase 6 sign-off still pending)
- **State:** awaiting validation
- **Last updated:** 2026-10-22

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
Tasks:
- [x] `store.QAPair` / `store.Repair` stored in `rag.tables.qa_pairs`; `SaveQAPairs(table, status, pairs)`
- [x] `qa_generator` agent: `{table?}` and `{doc?}` (the approved doc with column types) come from state. Glossary and related tables are reached through tools. It must test every SQL with `run_sql` and ends with `submit_pairs`.
- [x] `sql_repair` agent: the question, failing SQL and Postgres error come in the user message. It ends with `submit_sql {sql, explanation}`.
- [x] `Tools.ValidateSQL`: the same `runReadOnly` gate (SELECT/WITH only, included tables only, read-only tx, 5s timeout). Keeps a 3-row preview.
- [x] `sqlingest.GenerateQA`: generate, validate each pair, and auto-repair invalid pairs up to 2× (4 pairs in parallel). Approved pairs are kept and the rest replaced (deduplicated by question). Status → `qa_ready`.
- [x] Table page "Question → SQL pairs" (shown once the doc is approved):
  - per pair: valid/invalid, error, row preview, repair history (replaced SQL, its error, the agent's fix);
  - pair actions: Save & re-validate (clears approval), Repair (on demand, invalid only), Approve (valid only) / Unapprove, Delete;
  - table actions: Add & validate a manual pair; Generate/Regenerate; Approve table (keeps only approved pairs, status `approved`).
  - Every pair change sets status back to `qa_ready`.
- [x] Background jobs are generalized (`describe`, `generate Q→SQL`, `repair`). There is one job per table at a time, and pair/doc actions are refused while one runs.
- [x] `go vet ./... && go test ./...` passes. The store test now covers the `qa_pairs` round trip and ran against the live DB.

Checked by Claude on the **demo DB, by mistake**; it still has to be redone on `wms3pl` (not a substitute for your validation):
- `orders` and `customers` were described, answered and approved. Generation produced 8 pairs each, including joins (`orders`↔`customers` via FK-less `cust_id`) and glossary-based filters (`stat_cd <> 9`, region `E`). All 16 were valid on the first try, so **auto-repair during generation was not exercised live**; it uses the same `Repair` path as the button.
- I added a manual pair with wrong column names (`channel`, `amount`, `status`). It was flagged invalid with the PG hint. Repair fixed it to `chnl`/`amt`/`stat_cd`, and the history shows the old SQL, its error and the fix.
- Refusals work for: approving an invalid pair, Approve table with nothing approved, a stale pair index, an empty question/SQL, and any action while a job runs.
- Editing an approved pair to broken SQL made it invalid and cleared its approval. After fixing it, deleting one pair and approving the table, only the 2 approved pairs remained and status was `approved`.
- Langfuse has one trace per run (`qa <table>`, `repair <table>`, session = table) showing the tool calls (e.g. qa orders: 8× `run_sql`, 3× `get_glossary`, 3× `describe_table`).
- Test state on the demo DB was wiped: all tables are back to `new` and the glossary is empty.

User validates:
- [x] Describe → answer → approve a table, then Generate pairs: about 8 pairs, including joins, using glossary meanings
- [x] Invalid SQL triggers repair, and the repair history is visible (add a pair with wrong column names, then press Repair; or watch for auto-repairs during generation)
- [x] A pair that can't be repaired stays flagged as invalid (e.g. SQL for a question the data cannot answer)
- [x] Manual edits re-validate; Approve table leaves only approved pairs (status `approved`)
- [x] Langfuse: `qa <table>` and `repair <table>` traces show the agents' tool calls

Validated by user:
Notes:

### Phase 5: Load SQL knowledge + search tester
Tasks:
- [x] `sqlingest.Load(table)`: for an included table with status `approved`/`loaded`, `ReplaceSource` (source = table, kinds `table`/`column`/`value`/`qa_pair`) writes:
  - `table`: `schema.table: <description>`;
  - `column`: `schema.table.col (type): <description>`, metadata `{table, column}`;
  - `value`: one per distinct low-card value, `schema.table.col = 'VALUE' (<meaning>)`, metadata `{table, column, value}`;
  - `qa_pair`: content = question, metadata `{table, sql, tables}` (`tables` from the SQL's EXPLAIN plan).
  - Status → `loaded`.
- [x] Tables page: "Load approved" (included + `approved` or `loaded`) runs as a background `load` job, 4 at a time
- [x] `/review/search`: query, kind filter (all or one), top-k; query gets the BGE prefix; shows distance, kind, source, content (+ SQL for pairs) and per-kind record counts. Nav link added.
- [x] Fix: `embedBatch` 64 → 32. TEI rejects batches over its default `--max-client-batch-size` 32 (422); earlier phases never embedded more than 1 text at a time.
- [x] `go vet ./... && go test ./...` passes. New `TestValueMeaning` (no DB).

Checked by Claude on `wms3pl` (not a substitute for your validation):
- `public.asn` with one manual approved pair (cancelled ASNs) → Load: status `loaded`; 1 table, 41 column, 258 value, 1 qa_pair records. Reload: same counts, new ids (idempotent).
- Value records carry the doc's meaning, e.g. `public.asn.asn_status = 'cancelled' ('cancelled' (166 records) - shipment cancelled.)`. The qa_pair metadata has `tables: ["public.asn"]`.
- Search "cancelled ASNs" (all kinds): the pair (0.117), then `asn_status = 'cancelled'` (0.210). Kind `column`, "when did the shipment arrive at the warehouse": `expected_arrival_date` first. An unknown kind falls back to all.
- Test state wiped afterwards: `public.asn` back to `doc_approved` with no pairs, `rag.embeddings` empty. No `wms3pl` table has approved pairs yet, so a full load needs Phase 4 work first.

User validates:
- [x] Approve pairs for a few tables, then Load approved: tables become `loaded`; Search shows counts per kind (table, column, value, qa_pair)
- [x] Sample questions return relevant hits (pairs, columns, coded values with meanings)
- [x] Load approved again: counts unchanged (idempotent)

Validated by user:
Notes:

### Phase 6: Unstructured documents
Tasks:
- [x] `docingest.Text(format, data)`:
  - `pdf`: `ledongthuc/pdf`, text rebuilt from positioned glyphs (`Page.Content()`), pages joined by a blank line; a panic in the lib becomes an error; no text → "OCR is not supported" error;
  - `docx`: `archive/zip` + `encoding/xml` (`w:t`, `w:tab`, `w:br`, blank line per `w:p`; `HeadingN` style → markdown `#`×N);
  - `html`: `html-to-markdown/v2`; `text` (`.txt`/`.md`): raw; anything else → error.
- [x] `FormatOf(name, contentType)` (Content-Type first, else extension) and `Fetch(url)` (30 s timeout, non-200 → error, 50 MB cap)
- [x] `Split(text)`: sections at markdown headings, then blank-line paragraphs packed to ~1500 bytes with ~200 bytes overlap (word boundary); oversize paragraphs cut at whitespace. Heading → metadata.
- [x] `Ingest(source, format, data)`: Text → Split → `ReplaceSource(source, ["doc_chunk"])`, metadata `{heading, chunk}`. NUL/invalid UTF-8 stripped. No chunks → error, so a bad re-upload never wipes a source.
- [x] `store.SourceCounts(kind)` / `store.SourceRecords(kind, source)`
- [x] `/review/docs`: upload a file or enter a URL (source = file name or URL), list sources with chunk count and load time, `?source=` chunk preview. Nav link added. Search links `doc_chunk` hits to the preview and shows their heading.
- [x] `go vet ./... && go test ./...` passes. New `TestSplit` (size, overlap, headings, nothing lost) and `TestDocxText` (in-test zip). No DB.

Checked by Claude, no DB/TEI (not a substitute for your validation):
- Fetch → Text → Split on real inputs: go.dev Effective Go (HTML, 107 chunks, headings such as "Constants"), `README.md` (4 chunks, headings), arXiv 1706.03762 (PDF, 33 chunks), IRS W-4 (PDF, 26 chunks), a 1-page dummy PDF. `.png` → unsupported-format error; a 404 URL → `404 Not Found` error.
- First PDF attempt used `GetPlainText`, which dropped word spaces ("AttentionIsAllYouNeed"); fixed by rebuilding text from glyph positions.

Checked by Claude live on `vectors_wms` through `/review/docs` (not a substitute for your validation):
- Uploads: `README.md` (4 chunks), a generated `policy.docx` (2 chunks, headings "Damaged goods" / "Cycle counts"), `dock.txt` (1), `labels.html` (2, preview shows "Pallet labels" / "Hazmat"). URLs: arXiv PDF (33 chunks, ~5 s), go.dev Effective Go (107 chunks, ~13 s, synchronous).
- `pic.png` → 400 "unsupported format"; empty form → 400 "choose a file or enter a URL"; nothing written.
- Search (kind `doc_chunk`, top hit): "how long are damaged pallets quarantined" → `policy.docx` (0.239); "what label goes on outbound pallets" → `labels.html` (0.266); "multi-head attention scaled dot product" → arXiv (top 3); "how to book a dock slot" → `dock.txt` (0.211).
- Re-ingest of `README.md` and the arXiv URL: per-source counts and the SQL kinds (table 24, column 917, value 3823) unchanged; README rows got new ids.
- Test chunks deleted afterwards (149 `doc_chunk` rows); SQL kinds untouched.

User validates:
- [x] `/review/docs`: ingest one each of PDF, DOCX, HTML file, TXT/MD and a URL; each lists with a chunk count and the preview shows headings and overlap
- [x] An unsupported file (e.g. `.png`) is refused and nothing is written
- [x] `/review/search`, kind `doc_chunk`: a question about a loaded doc returns its chunks; the source link opens the preview
- [x] Ingest the same file/URL again: chunk count unchanged, other sources and SQL kinds untouched

Validated by user:
Notes:

### Phase 7: User-facing chat agent
Tasks:
- [x] `search_knowledge(query, kind?, k?)` tool (`Tools.Search()`, kept out of `All()`):
  - semantic search over `rag.embeddings` with the BGE query prefix;
  - empty kind = all kinds; an unknown kind errors with the valid list;
  - k defaults to 8, max 20;
  - returns kind/source/content/distance/metadata (minus `embed_model`).
- [x] `assistant` agent (`sqlingest.NewAssistant`): `All()` + `search_knowledge`, no `ask_human`.
  - It searches first. For data questions it adapts `qa_pair` SQL, uses column/value hits, aggregates in SQL and shows the SQL.
  - For policy questions it answers from `doc_chunk` hits with source and heading. It says when neither source settles the question.
- [x] Registered first in the MultiLoader, so `assistant` is the `/ui/` default.
- [x] `bgeQueryPrefix`/`kinds` moved from `review` to `store.QueryPrefix`/`store.Kinds` (shared by `/review/search` and the tool).
- [x] `go vet ./... && go test ./...` passes. No new unit test; the tool is thin glue over `store.Search`.

Checked by Claude on `wms3pl` + `vectors_wms` via `/api/run`, with a test server on :8090 (not a substitute for your validation):
- **`google.gemma-3-12b-it` (the current `.env` model) cannot drive any agent.** It writes tool calls as `tool_code` text instead of calling the tools. `explorer` fails the same way, so this is the model, not Phase 7. The checks below ran with `LLM_MODEL=zai.glm-4.7` as an env override; `.env` is unchanged.
- "How many ASNs are cancelled?" → `search_knowledge` hit `asn_status = 'cancelled'` → `run_sql` → 166, with the SQL shown.
- "How many sales orders are there per status?" → `search_knowledge` (all, then `qa_pair`: no hits) → `describe_table` → GROUP BY in SQL. It gave 8 statuses with counts and the lifecycle meanings from the value hits.
- Mixed question with a test doc (`ops-handbook-test.md`): the doc answer (quarantine bay Q1, 72 h) cited source and heading "Damaged goods", plus `stock_adjustment` count 1767 via SQL.
- "Average employee salary?" → searched and listed tables, then said there is no employee/salary data. No invented number.
- Langfuse: one trace per turn, `invoke_agent assistant` → `generate_content` + `search_knowledge` / `run_sql` / … spans.
- Not exercised: a `qa_pair` hit, because no table has approved pairs loaded (`qa_pair` count is 0); and an excluded-table refusal, because all 24 are included and it is the same `run_sql` gate checked in Phase 2.
- Test doc chunks deleted afterwards; SQL kinds unchanged (table 24, column 917, value 3823).

User validates:
- [x] Switch `LLM_MODEL` to a tool-calling model (e.g. `zai.glm-4.7`), restart, and `/ui/` lists `assistant` first
- [x] Data questions (counts by status/code, joins) return correct numbers with the SQL shown
- [x] With approved pairs loaded: a question close to a pair reuses or adapts its SQL
- [x] With a doc ingested: a policy question answers from it and cites source and heading
- [x] A question neither source covers is declined without invented numbers
- [x] Langfuse: each turn is one trace showing `search_knowledge` and the SQL tool calls

Validated by user:
Notes:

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
- **2026-10-08: `wms3pl` is the working source DB.** From now on, all runs and checks use `wms3pl` + `vectors_wms` (the `.env` defaults); the demo `source`/`vectors` DBs are not used. This also settles the earlier open question: sending `wms3pl` data to the Bedrock LLM and to local Langfuse is allowed. `TestSourceDB` is now DB-agnostic: it uses the first two introspected tables, with a `generate_series` query for truncation. It passes on `wms3pl`.
- **2026-10-08: Phase 4 agents get all read-only tools (deviation).** `qa_generator` and `sql_repair` both use `Tools.All()` plus their submit tool. The plan gave each a subset, but `list_tables` helps find FK-less join partners and the extra tools cost nothing.
- **2026-10-08: Repair input via user message.** `sql_repair` gets the question, SQL and error in the user message instead of state, so it can be tried as-is in `/ui/`.
- **2026-10-08: Repair history semantics.** Each `repairs[]` entry is a *replaced* version: `{sql, error, fix}`, meaning this SQL failed with this error and the agent replaced it, explaining `fix`. An agent failure is recorded as an entry with an unchanged SQL. Manual edits are not recorded.
- **2026-10-08: Validation preview.** `ValidateSQL` reuses `runReadOnly` (which reads up to 21 rows) and keeps 3 rows as the preview, rather than reading exactly 1 row. A query returning 0 rows counts as valid; the preview shows "0 rows" so the reviewer can judge.
- **2026-10-08: Regenerate keeps approved pairs.** It replaces only unapproved ones, so accepted work is not lost. Approve table drops unapproved pairs.

- **2026-10-08: Real source DB `wms3pl` added.** `gyco_tenant_wms3pl.sql` (pg_dump 16) was restored into DB `wms3pl` in the pgvector container, with its own vector DB `vectors_wms`. `source_ro` has SELECT on `public` only, so `oldpipe` (old pipeline artifacts, including 563 golden queries) stays hidden from the agents. ANALYZE has been run. It has 24 tables, 0 declared FKs and 0 comments. Introspection works (24 tables, 2.3s). Switch by setting `SOURCE_DATABASE_URL=postgres://source_ro:source_ro@localhost:5432/wms3pl` and `VECTOR_DATABASE_URL=postgres://postgres:postgres@localhost:5432/vectors_wms`. The restore is manual and not in initdb, so `docker compose down -v` wipes it.

- **2026-10-08: Value meanings (deviation).** Glossary answers are free prose keyed by question, not by value, so the meaning is the first fragment (split on `,` `;` newline or sentence end) of the column doc, then the column's glossary answers, that names the value as a whole word and has other text. Naive by design (marked `ponytail:`); ask the describer for per-value meanings if value search needs it.
- **2026-10-08: qa_pair `tables` at load time.** Computed from the SQL's EXPLAIN plan when loading (shared `planRelations` with `run_sql`), so no stored pair format change; a pair whose SQL no longer plans fails the load.
- **2026-10-08: BGE query prefix is a constant in `review`.** It only fits `bge-*-en-v1.5`; make it config if the embed model changes.

- **2026-10-12: PDF text from glyph positions (deviation).** `GetPlainText` drops word spaces on many PDFs (e.g. LaTeX papers). `pageText` walks `Page.Content()` glyphs and inserts a space for an X gap > 0.15×font size, a newline for a Y change > 0.5×, a blank line for > 1.8×. Fixed thresholds (`ponytail:`); stream order, so multi-column pages may interleave. Some PDFs get a blank line per text line, and math fonts can yield junk glyphs; neither breaks chunking.
- **2026-10-12: DOCX headings.** `HeadingN` paragraph styles become `#`×N lines so `Split` gets sections from DOCX too (the plan only said `w:t` + newline per `w:p`).
- **2026-10-12: Doc source naming, no new table.** Source = uploaded file name or the URL; re-ingesting the same name replaces its chunks. The docs list comes from `rag.embeddings` grouped by source.
- **2026-10-12: Synchronous ingest.** `/review/docs` POST runs Fetch/Text/Split/embed in the request (`ponytail:`); move to the background job runner if large docs time out.
- **2026-10-12: Chunker named `Split`.** `Chunk` is the result type, so the function is `Split`.
- **2026-10-12: One combined chat agent (deviation).** The plan had separate text-to-SQL and doc-RAG agents. The user chose one `assistant` agent so that mixed questions work from a single entry point. Chat lives in ADK `/ui/` only, with no `pg_trgm` value lookup (the agent uses `run_sql` ILIKE); add one if misspelled names fail.
- **2026-10-12: BGE prefix and kinds live in `store`.** `store.QueryPrefix` and `store.Kinds` replace the `review` constants now that both `/review/search` and `search_knowledge` need them.
- **2026-10-12: Agents need a tool-calling LLM.** `google.gemma-3-12b-it` on the Bedrock endpoint emits `tool_code` text instead of tool calls, so every tool-using agent stalls after its first turn. `zai.glm-4.7` works.
- **2026-10-25: BIRD mini-dev as a second eval set.** `bird/setup.sh questions` writes 500 PG cases as JSONL (tags = difficulty, db_id), in two variants: `bird.jsonl` (no hint) and `bird-evidence.jsonl` (BIRD's `evidence` appended as `Hint:`; this is the leaderboard setting). `bird/setup.sh restore <BIRD_dev.sql>` loads all 11 DBs (75 tables, one `public` schema) into DB `bird` with vector DB `vectors_bird`. The restore is manual like wms3pl's, so `docker compose down -v` wipes it. Gold SQL is unaudited.

## Open questions / blockers
- No delete button for doc sources: `DELETE FROM rag.embeddings WHERE kind = 'doc_chunk' AND source = …`.
- URL ingest fetches any URL the server can reach (no SSRF guard); fine while `/review/` is local-only.
- Load does not remove records of tables that were loaded and later excluded or dropped. Delete those by hand (`DELETE FROM rag.embeddings WHERE source = …`).
- Re-introspection does not remove `rag.tables` rows for tables dropped from the source. Delete those by hand for now.
- Docker Desktop has about 8 GB RAM, below Langfuse's recommended 16 GiB. It runs for now; raise it if Langfuse or ClickHouse get OOM-killed.

### Eval accuracy (wms3pl eval)

Source plan: `C:\Users\Admin\.claude\plans\what-are-the-best-compiled-locket.md` (Phase A: fix the ruler; Phase B: fix the agent).
Current scope: `C:\Users\Admin\.claude\plans\c-users-admin-claude-plans-what-are-the-dreamy-clock.md` (Phase A code-only).
Baseline run: `eval-out/post-fk-20261022-130939.jsonl` (167/226 pass, 5 near). All eval runs are done by the user.

#### Phase A: measurement

- [x] A1a temperature 0 on assistant (`internal/sqlingest/agents.go` NewAssistant)
- [x] A1b `-merge a.jsonl,b.jsonl,c.jsonl`: pass@all/any/majority + flip list (`cmd/eval/main.go`)
- [ ] A2 feed adjudication back into YAML: needs human review; blocked, source `eval-out/adjudication.json` gone
- [x] A3 NEAR diffs: `diff` field in JSONL + `near:` section in summary (`cmd/eval/main.go`)
- [ ] A4 fix 9 scorer false-fails: blocked, `eval-out/adjudication.json` gone; use A3 NEAR diffs as new source
- [x] A5 `-platform-ruler` honours `alt_sql` (`cmd/eval/main.go` runCase)
- [ ] A6 full-suite gold audit (judge prompt, question+gold mode): needs human review; `eval-out/adjudicate/judge-prompt.md` gone
- [ ] A7 ambiguity policy: tag `ambiguous: true` + alt_sql per interpretation: needs human review
- [x] A8 `-check`: alt_sql must differ from gold, alt row range, no clock reads (CURRENT_DATE/now()/'today'…); explicit LIMIT allowed per yaml ROW-CAP RULE (`cmd/eval/main.go`)
- [x] Opus review fixes: diffRows reuses score's columns (implied constants skipped), platform miss reports expected_sql reason, `-merge` rejects empty path
- [x] Tests for A1b/A3/A5/A8 in `cmd/eval/eval_test.go`; `go build ./... && go test ./...` green

#### User runs after Phase A code (Claude reports tokens, $ cost, projected full-run cost)

- [x] `go run ./cmd/eval -check`: 226 cases, 0 bad (offline)
- [x] `go run ./cmd/eval -rescore eval-out/post-fk-20261022-130939.jsonl -label rescore-postfk`: 167/226 pass, 5 near. s1-089/s1-102 = NULL vs label text (scorer false-fail, A4 input); s3-001/015/017 = agent returned extra rows (offline)
- [x] `go run ./cmd/eval -merge eval-out/pre-fk-20261022-130327.jsonl,eval-out/post-fk-20261022-130939.jsonl` (expect ~24 flips): got pass@all=153 pass@any=177 flips=24 (offline, no LLM)
- [x] Temperature-0 noise check, s3 tier x2 (`s3-t0a-20261022-161855`, `s3-t0b-20261022-162002`): 1 flip (s3-017) vs 4/17 before; pass 7 and 8/17; $0.118 + $0.121
- [x] One full run at temperature 0 as new baseline: `eval-out/t0-baseline-20261022-162837.jsonl`. 153/226 pass (68%), 5 near, 0 agent errors. Tokens: 4,541,527 prompt + 217,425 output, 754 model calls. Cost $0.81 ($0.0036/turn). vs post-fk (167): pass@all=146, pass@any=174, 28 flips (21 lost, 7 won). Net -14 exceeds the ~±5 expected from 24-28 random flips, so either post-fk was a lucky draw or temp 0 hurts; a second t0 run ($0.81) settles which. Lost: s0-002/010/012, s1-014/017/037/040/041/045/054/081/113/120, s2-012/014/023/024/025/034/036, s4-014. Won: s0-041, s1-067/105, s2-010/017/033, s3-013.
- [x] Second t0 run: `eval-out/t0-b-20261022-163519.jsonl`. 162/226 pass (72%), 5 near, 0 agent errors. Tokens: 4,620,695 prompt + 222,461 output. Cost $0.83. t0a vs t0b: pass@all=146, pass@any=169, 23 flips (7 lost, 16 won). **Temperature 0 does not reduce noise** at full scale (23 flips vs 24-28 at default temp); the earlier s3-only 1-flip result was a small sample. Either the endpoint ignores `temperature` or the model is nondeterministic anyway. Single-run deltas under ~±10 are noise.
- [x] **Phase B baseline = 3-run majority** over post-fk + t0a + t0b: majority=161, pass@all=142, pass@any=179, 37 flips across 3 runs. Judge a Phase B change by 3 runs (~$2.50) vs this majority.

#### Never-pass analysis (3 runs, 2026-10-22, offline)
- 47 cases fail in all 3 runs (s0 6, s1 13, s2 11, s3 9, s4 8; 2 ambiguous). 142 always pass, 37 flip.
- Scorer matches columns by name then by values, so renames are free; the 47 are real value differences, not naming. 4 are NEAR scorer false-fails (s1-089, s1-102, s3-001, s3-015), A4 input.
- Dominant cause is business-definition mismatch, not SQL mechanics: gold defines "active"/"sellable" as active_flag AND the table's status column (sku_status vs product_status, mapping_status...), agent picks one or the other or a different column (sku_type). 2 of 47 have SQL errors, 0 agent errors.
- active_flag alone is not the lever: gold uses it in 189/226; agent omits it in 64/196 failing run-cases but also in 111/482 passing ones (it is true on every row in many tables).
- Knowledge base state: 24 tables loaded with docs, 238 glossary entries, **0 qa_pairs**. The approved-pairs channel has never been exercised on wms3pl.
- Expected yield: B1 lint/B3/B5 attack mechanics and will likely land inside the ±10 noise band. Larger levers: tenant conventions (status semantics per table) into glossary/docs and loaded qa_pairs for the join-heavy tiers.

#### Business-definition fixes (2026-10-22)
Plan: `C:\Users\Admin\.claude\plans\can-we-fix-the-vectorized-pnueli.md`.
- [x] `maxText` 50 → 120 (`internal/sqlingest/schema.go`); `-shortcut` prints mean tables dropped per card (9.40 → 9.56, budget unchanged).
- [x] 9 business-rule leads in `docker/wms3pl-doc-fixes.sql` (active client, delivery_result, dispatched = status in dispatched/in transit/delivered/closed, shipment facts in public.shipment); applied to vectors_wms and re-embedded.
- [x] Gold corrected in place, no notes: s1-026, s1-036, s2-013, s4-002, s0-041, s4-005 (question); s1-038, s2-031, s3-008, s4-001, s4-011 (SQL); s3-009 (alt_sql + ambiguous). `-check` 0 bad. Opus review: 2 conflicts found and fixed.
- [x] Baseline rescored on corrected gold (offline): majority 162, pass@all 143.
- [x] 3 runs `def-a/b/c`: 161, 162, 160 pass. Majority **162 (+0)**, pass@all 141, flips 39. Tokens 5.54M/4.93M/4.84M prompt, 233k/218k/214k output; cost $0.97 + $0.87 + $0.85 = $2.69 (~$0.90/run, +10% vs before from longer descriptions).
  - Targeted 15 cases: majority 0 → 5 (s0-023, s1-107, s1-114, s1-013, s1-015).
  - Gold-edited: +2 (s1-036, s2-013), -1 (s3-009).
  - Rest: -6. Always-pass cases now failing majority: s0-020 (3/3 now use sales_order_line.line_status), s3-006 (3/3 drop on_hand_qty), s1-073 (2/3 add status <> 'cancelled'), s1-049, s2-022, s3-009.
  - Not accepted yet: gain on targeted cases is cancelled by regressions. Next: isolate maxText vs leads (revert maxText to 50, keep leads, 3 runs ~$2.50).
- [x] Isolation: `maxText` back to 50; the 9 leads shortened to ≤48 chars (long leads stripped from vectors_wms, short applied, re-embedded). 3 runs `iso-a/b/c`: 169, 163, 159. Majority **169 (+7 vs 162)**, pass@all 146 (+3), flips 30. Tokens 4.41M/4.78M/4.66M prompt, 221k/221k/225k output; cost $0.79 + $0.85 + $0.83 = $2.48.
  - Long descriptions caused the def-run regressions: all 6 pass again; only s2-018 (always-pass) now fails majority.
  - Short rules are too terse: targeted 0 → 1 (s1-114 only); s0-023, s1-107, s1-013, s1-015 lost again.
  - Gold-edited +2 (s1-036, s2-013). Rest +4 net (11 won, 7 lost, mostly known flippers).
  - +7 is below the ~10 noise bar: likely real but unproven. Current working tree = this config.
  - Session eval spend: $6.81 (t0 ×2 $1.64, def ×3 $2.69, iso ×3 $2.48).

#### Phase B: agent (baseline: 3-run majority 161/226; accept a change only if its 3-run majority beats 161 by more than the flip noise, ~10)

- [ ] B1 deterministic SQL lint in `runSQL` (`internal/sqlingest/tools.go`)
- [ ] B2 post-run self-check model call (eval-only flag first)
- [ ] B3 raise `maxText` 50 → ~200 for descriptions (`internal/sqlingest/schema.go`)
- [ ] B4 log `dropped` per case; cap FK-hop tables if dropped > 0 on failures
- [ ] B5 sweep `maxExampleDist` 0.2/0.3/0.4 (`internal/sqlingest/schema.go`)
