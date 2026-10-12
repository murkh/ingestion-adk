# Ingestion pipeline (Go + adk-go + PostgreSQL/pgvector + HF embeddings via TEI + Langfuse) with review UI

## Context
Greenfield repo (`ingestion-adk`, empty). Goal: build an ingestion pipeline whose output is a pgvector store that a later step uses for retrieval:
1. **Text-to-SQL**: introspect a source Postgres DB and produce embeddable knowledge: table/column descriptions, low-cardinality values, and validated question→SQL pairs.
2. **Unstructured**: PDF, DOCX, TXT/MD, HTML/URLs → chunks → embeddings.

Ambiguity is resolved by a **human in the loop** rather than by LLM guesses. Work ships in **phases, each one manually validated by the user before the next starts**. A UI covers testing the whole flow now, and chat gets added later.

Decisions made with the user:
- **Go** with **Google ADK for Go**: `google.golang.org/adk/v2`, v2.5.0.
- **LLM**: adk-go's experimental `model/openaimodel`, which wraps openai-go, with `API: openaimodel.APIChatCompletions`. Works with any OpenAI-compatible server. `APIKey` is always set explicitly.
- **Embeddings**: a downloaded Hugging Face model (`BAAI/bge-small-en-v1.5`, 384 dims) served by a **TEI** sidecar. Its OpenAI-compatible `/v1/embeddings` is called via `openai-go/v3`.
- **Postgres** is both the source DB and the pgvector store, with separate DSNs.
- **UI**: the adk-go web launcher serves the **ADK web UI** at `/ui/` (agent chat, events, state, traces) and the REST API at `/api/`. **Minimal server-rendered review pages** sit at `/review/` on the same server. They are served by **Gin** using `html/template` and plain forms, with no JS build.
- **Observability**: **self-hosted Langfuse v4** in docker-compose, receiving adk-go's OpenTelemetry spans over OTLP/HTTP. There is no official Langfuse Go SDK and none is needed.

## Architecture
- One binary, `cmd/server`, runs everything: `go run ./cmd/server web api webui review`.
  - `web.NewLauncher(api.NewLauncher(), webui.NewLauncher(), review.Sublauncher{...})`, wrapped in `universal.NewLauncher(console.NewLauncher(), ...)`.
  - The review sublauncher implements `Keyword/Parse/CommandLineSyntax/SimpleDescription/SetupSubrouters(*mux.Router, *launcher.Config)/UserMessage`.
  - In `SetupSubrouters` it builds a **Gin** engine (`gin.New()` + `gin.Recovery()` + `gin.Logger()`) for all review pages and handlers, and mounts it with `router.PathPrefix("/review/").Handler(ginEngine)`.
  - That mount is registered **before** the API and UI prefixes, because gorilla/mux serves the first match.
  - Templates load into Gin via `engine.SetHTMLTemplate(template.Must(template.ParseFS(templatesFS, "templates/*.html")))`.
  - `agent.NewMultiLoader(...)` registers the pipeline agents (`explorer`, `describer`, `qa_generator`, `sql_repair`) so they can also be tested directly in the ADK web UI. Future chat agents get added there too.
  - Sessions use `session.InMemoryService()` for now. `session/database` (GORM + Postgres) is available when chat history needs to persist.
- Deterministic steps are plain Go: introspection, value sampling, conversion, chunking, embedding, writes and the final SQL validation gate.
- LLM steps are adk `llmagent`s **that use function tools** (`tool/functiontool`) to explore the source DB, check their own SQL and raise questions for humans. They run programmatically via `runner.New` with an in-memory session.
- `OutputSchema` coexists with tools through ADK's injected `set_model_response` tool.

### Agent tools (`internal/sqlingest/tools.go`)
All tools are read-only and run against the **source DB only**, never the vector DB.
- Table/column arguments are checked against `rag.tables`, which limits them to included tables, and are quoted with `pgx.Identifier`.
- SQL runs through a shared `runReadOnly`:
  - SELECT/WITH only;
  - `pgx.ReadOnly` transaction;
  - `SET LOCAL statement_timeout='5s'`;
  - at most 20 rows returned;
  - on failure, the Postgres error (message, detail, hint, position) goes back to the agent so it can self-correct.

| Tool | Returns |
|---|---|
| `list_tables()` | included tables with a one-line summary |
| `describe_table(table)` | introspected info: columns, types, PK/FK, comments, low-card values |
| `sample_rows(table, limit≤20)` | rows |
| `column_profile(table, column)` | null fraction, n_distinct, min/max, top values (`pg_stats`, plus a bounded query) |
| `run_sql(sql)` | rows or the Postgres error. Used to probe joins and to test the agent's own SQL |
| `get_glossary(scope)` | human answers for that table/column plus global ones |
| `ask_human(column, question, guess)` | Records the question in `rag.tables.doc.questions` without blocking, and returns "recorded". This is the HITL hook; the agent must use it instead of assuming. |

| Agent | Tools |
|---|---|
| `describer` | all of the above |
| `qa_generator` | `describe_table`, `sample_rows`, `get_glossary`, `run_sql`. Tests every SQL before emitting it. |
| `sql_repair` | `describe_table`, `column_profile`, `get_glossary`, `run_sql` |

- Agents' claims are never trusted. Every final pair still passes the deterministic `ValidateSQL` gate, which uses the same `runReadOnly`.
- HITL happens in the review pages, not through ADK tool confirmation. The web UI's rendering of `adk_request_confirmation` is unverified, and form-based review is simpler and persistent.

### Tracing (Langfuse)
- adk-go emits OTel spans:
  - `invoke_agent <name>`;
  - `generate_content <model>` with `gen_ai.*` and token usage attributes;
  - `execute_tool <name>` with the tool's args and response.
- The launcher starts telemetry, sets the global providers and exports through the env vars below. The programmatic runner runs in the same process, so its spans are exported too. **No exporter code is needed.**
  ```
  OTEL_SERVICE_NAME=ingestion-adk
  OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:3000/api/public/otel
  OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic <base64(pk:sk)>,x-langfuse-ingestion-version=4
  OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=SPAN_ONLY   # prompts/completions as span attrs
  ```
- The run helper in `agents.go` wraps each pipeline operation in one root span. ADK spans nest under it, so each operation shows as one trace in Langfuse.
  - Span name: `otel.Tracer("ingest").Start(ctx, "describe public.orders")`.
  - Attributes: `langfuse.trace.name`, `langfuse.session.id=<table>` (groups all runs for one table), `langfuse.trace.tags=[phase]`.
- **Contingency (only if Phase 1 shows Langfuse not rendering prompts/completions).** ADK writes them to `gen_ai.input.messages`/`gen_ai.output.messages`, which Langfuse may not map.
  - Fix: a small `sdktrace.SpanExporter` wrapper that copies them to `langfuse.observation.input`/`output`.
  - Wiring: pass it via `launcher.Config.TelemetryOptions: telemetry.WithSpanProcessors(...)`.
  - Lives in `internal/obs/obs.go`, which is only created if needed.

### Postgres (vector DB, schema `rag`; embedded `schema.sql`, applied at startup)
```sql
CREATE EXTENSION IF NOT EXISTS vector;
CREATE TABLE rag.tables (            -- one row per source table; drives the review workflow
  name text PRIMARY KEY,             -- 'public.orders'
  included boolean NOT NULL DEFAULT true,
  info jsonb NOT NULL,               -- introspection: columns, PK/FK, comments, samples, low-card values
  doc jsonb,                         -- {description, columns:[{name,description}], questions:[{column,question,guess,answer}]}
  qa_pairs jsonb,                    -- [{question, sql, valid, error, repairs:[{sql,error}], approved}]
  status text NOT NULL DEFAULT 'new'
    CHECK (status IN ('new','described','doc_approved','qa_ready','approved','loaded')),
  updated_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE rag.glossary (          -- human answers, reused as context for every later LLM call
  id bigserial PRIMARY KEY, scope text NOT NULL, term text NOT NULL, meaning text NOT NULL,
  UNIQUE (scope, term));
CREATE TABLE rag.embeddings (
  id bigserial PRIMARY KEY,
  kind text NOT NULL CHECK (kind IN ('table','column','value','qa_pair','doc_chunk')),
  source text NOT NULL, content text NOT NULL, metadata jsonb NOT NULL DEFAULT '{}',
  embedding vector(<dim>) NOT NULL, created_at timestamptz NOT NULL DEFAULT now());
-- hnsw (embedding vector_cosine_ops), btree (kind, source)
```
- `<dim>` comes from probe-embedding a string at startup. If it doesn't match the existing column's `atttypmod`, startup fails with an error.

### Layout
```
PROGRESS.md  docs/PLAN.md
go.mod  docker-compose.yml (pgvector, TEI, Langfuse stack)  .env.example (+ OTEL_* / LANGFUSE_INIT_*)  README.md (per-phase run/validate steps)
docker/source-seed.sql            # demo source DB with deliberately ambiguous bits (stat_cd codes, amt w/o unit, FK-less join, stg_ table)
cmd/server/main.go                # env (mustEnv, fail fast), pools, model, embedder, agents, launcher wiring
internal/store/store.go           # pgxpool+pgxvec, schema.sql, Embed(), ReplaceSource(), Search(), rag.tables/glossary CRUD
internal/store/schema.sql
internal/sqlingest/introspect.go  # information_schema/pg_catalog/pg_stats → info jsonb
internal/sqlingest/tools.go       # runReadOnly + functiontools listed above
internal/sqlingest/agents.go      # openaimodel; describer + qa_generator + sql_repair llmagents (OutputSchema/OutputKey); run helper
internal/sqlingest/sqlingest.go   # Introspect, Describe, GenerateQA, ValidateSQL, Load
internal/docingest/docingest.go   # Load(src) pdf/docx/html/url/text + Chunk()
internal/review/review.go         # sublauncher + gin engine + handlers
internal/review/templates/*.html  # embedded via //go:embed
*_test.go                         # one small test file per package with non-trivial logic
```

## Progress tracking
- `docs/PLAN.md` holds a copy of this plan, committed in Phase 1. It is the reference design, and any change to it is recorded in the decision log.
- `PROGRESS.md` is the living tracker, updated as tasks finish and at every phase gate. It has four sections:
  - **Status**: current phase, state (`in progress` / `awaiting validation` / `validated`), last updated.
  - **Phases**: one checklist per phase, made of task items plus the *User validates* items. Each phase also records `Validated by user: <date>` (empty until sign-off) and a notes line for issues found during validation.
  - **Decision log**: dated entries for choices made and for deviations from the plan. Examples: the verified adk-go API differs from the plan; the Langfuse contingency was applied; a library swap.
  - **Open questions / blockers**.
- Rules:
  - Never tick a *User validates* item or fill `Validated by user` myself; only the user's sign-off does that.
  - Each phase ends with one commit containing code and `PROGRESS.md`, then a stop for validation.

## Phases (stop after each one for user validation)

**Phase 1: Foundation and connectivity**
- go.mod.
- docker-compose services:
  - `pgvector/pgvector:pg17`, with two DBs: `source` (seeded from `source-seed.sql`) and `vectors`;
  - TEI cpu image (pinned tag, `./models:/data`, host **:8081**, since ADK web uses :8080);
  - **Langfuse v4** stack, taken from the official compose with pinned tags:
    - `langfuse-web` on :3000 and `langfuse-worker`;
    - its own `postgres:17` (not exposed, kept separate from pgvector);
    - `clickhouse`, `redis` and `minio`.
- Langfuse uses `LANGFUSE_INIT_*` env vars for a headless bootstrap: org, project, user and a fixed public/secret key pair. The OTEL header is known up front, with no clicking in the UI.
- `store`: schema.sql, embedder, `ReplaceSource`, `Search`.
- `cmd/server` with the launcher wiring, plus a trivial `ping` llmagent on openaimodel. It has one dummy tool and an `OutputSchema`, to prove tools + schema + tracing end to end.
- `/review/` home page: DB OK, embed model and dim, LLM model name, and a link to Langfuse.
- *User validates:*
  - `docker compose up` works.
  - TEI curl on :8081 returns 384 floats.
  - `/ui/` chats with `ping` through your LLM endpoint.
  - `/review/` shows health, and the `rag.*` tables exist.
  - **Langfuse at :3000** shows the `ping` trace with nested agent → LLM → tool spans, token usage and the prompt/completion. If prompt/completion is missing, apply the contingency above.

**Phase 2: Introspection (deterministic, no LLM)**
- `Introspect(schema)` collects:
  - tables, columns, types, nullability, PK/FK, comments;
  - 5 sample rows;
  - low-card values from `pg_stats` (`n_distinct` between 1 and 50, `most_common_vals`). If stats are missing, it fails and tells the user to run `ANALYZE`.
- Results are upserted into `rag.tables.info`. Re-introspection keeps existing `doc` and `qa_pairs`.
- Pages:
  - `/review/tables`: list with status, a "Run introspection" form, and an **include/exclude** toggle (HITL for skipping staging/audit tables).
  - `/review/tables/{name}`: info view.
- **Agent tools** (`tools.go`) are built in this phase. They are registered on an `explorer` llmagent in the MultiLoader so they can be exercised from the `/ui/` chat.
- *User validates:*
  - The catalog matches the seed DB, and excluding `stg_*` works.
  - In `/ui/`, `explorer` answers questions such as "what values does orders.stat_cd have?" through tool calls, which are visible in the event view.
  - Write SQL and SQL against excluded tables are refused.

**Phase 3: Description agent and HITL ambiguity resolution**
- `describer` llmagent:
  - `OutputSchema` = TableDoc, which includes `questions[]` with `{column, question, guess}`.
  - Its instruction tells it to explore with its tools (profiles, samples, `run_sql` join probes for FK-less relationships). Where the data stays ambiguous (cryptic names, coded values, units/currency, implicit relationships, table purpose), it calls **`ask_human` instead of assuming**.
  - Only `{table}` is passed via state. The agent pulls everything else, including the glossary, through tools.
- Table page shows:
  - editable description fields;
  - one answer box per question.
- Table page actions:
  - **Save answers**, which writes to `rag.glossary`;
  - **Regenerate**, which re-runs with answers in context;
  - **Approve**, which sets status `doc_approved` and is blocked while questions remain unanswered.
- "Describe all pending" runs in the background with an errgroup limit of 4. Status is visible on refresh.
- *User validates:*
  - Questions are raised for the seeded ambiguities.
  - Answers flow into the regenerated docs.
  - Approval gating works.
  - Each describe run is one Langfuse trace (session = table) showing the tool calls the agent made.

**Phase 4: Q→SQL generation and validation**
- `qa_generator` llmagent:
  - Context: the approved doc via state; FK neighbors and the glossary via tools.
  - It must run each SQL through `run_sql` and fix it before emitting.
  - Output: about 8 pairs, including joins.
- `ValidateSQL`:
  - Allows only SELECT/WITH.
  - Runs in a `pgx.ReadOnly` transaction with `SET LOCAL statement_timeout='5s'`, reads 1 row, then rolls back.
  - Stores `valid` and `error` on the pair.
- `sql_repair` llmagent, run automatically when a pair fails validation:
  - Input: the question, the failed SQL and the Postgres error (message, detail, hint, position from `*pgconn.PgError`). It investigates with its tools and tests candidate fixes with `run_sql`.
  - `OutputSchema` = `{sql, explanation}`. The new SQL is re-validated, up to **2 repair attempts** per pair.
  - Each attempt is stored on the pair as `repairs: [{sql, error}]`, so the user can see what changed.
  - A pair still invalid after 2 attempts stays flagged for manual edit.
- The page lists pairs with their validity, a row preview, the error and the repair history.
- Per-pair actions: edit SQL and re-validate, **Repair** (one more agent attempt on demand), delete, approve.
- Table-level actions:
  - add a manual pair;
  - **Approve table**, which sets status `approved`.
- *User validates:*
  - Invalid SQL triggers an auto-repair, and the repair history is visible.
  - Pairs that can't be repaired stay flagged.
  - Manual edits re-validate, and only approved pairs remain.

**Phase 5: Load SQL knowledge into pgvector, plus a search tester**
- **Load approved** button. For each approved table, `ReplaceSource` writes:
  - a `table` record;
  - one `column` record per column;
  - one `value` record **per distinct value** of each low-card column (≤50 per column):
    - content = `schema.table.col = 'VALUE'`, plus the glossary meaning when one exists, e.g. `stat_cd = 9 (cancelled)`;
    - metadata = `{table, column, value}`;
  - one `qa_pair` record per approved pair, with content = question and metadata = `{sql, tables}`.
  - The table's status becomes `loaded`.
- `/review/search`: query box with a kind filter. The query is embedded with the BGE prefix `Represent this sentence for searching relevant passages: ` and results are top-k by `<=>`.
- *User validates:* counts per kind, relevant hits for sample questions, and reload is idempotent.

**Phase 6: Unstructured documents**
- `docingest.Load` dispatches on the input:
  - URLs: dispatch on Content-Type.
  - `.pdf`: `ledongthuc/pdf`.
  - `.docx`: stdlib `archive/zip` + `encoding/xml`, collecting `w:t` text with a newline per `w:p`.
  - `.html`: `html-to-markdown/v2`.
  - `.txt`/`.md`: raw.
  - Anything else returns an error.
- `Chunk`: splits on headings, then paragraphs; about 1,500 chars with about 200 overlap; nearest heading goes in metadata.
- `/review/docs`: file upload or URL, then load, chunk, embed and `ReplaceSource` (kind `doc_chunk`); lists sources with chunk counts and a chunk preview.
- *User validates:* each format ingests, search returns relevant chunks, and re-ingest is idempotent.

**Phase 7: User-facing chat agent** (added 2026-10-12; replaces the "Future: chat" note)
- One combined `assistant` agent, not separate text-to-SQL and doc-RAG agents. Its tools are the Phase 2 read-only tools plus `search_knowledge(query, kind?, k?)` over `rag.embeddings`.
- It searches first, then:
  - for data questions, adapts `qa_pair` SQL, uses column and value hits, runs SQL and shows it;
  - for policy questions, answers from `doc_chunk` hits with source and heading.
- It says so when neither source settles the question.
- It is registered first in the MultiLoader, so it is the `/ui/` default. There is no new UI.
- *User validates:* data, doc, mixed and unanswerable questions in `/ui/`, and the Langfuse traces.

## Risks / verify at phase start
- `openaimodel` is experimental. `OutputSchema` relies on the injected `set_model_response` tool, so the LLM server must support tool calling. Verified in Phase 1 via the `ping` agent with a schema.
- Confirm the session `Service` create method and the `runner` usage against v2.5.0 source (Phase 1).
- Confirm the `functiontool.New` signature, and that tools work together with `OutputSchema` on openaimodel (Phase 1 `ping` agent gets one dummy tool plus a schema).
- Pin the TEI and Langfuse image tags.
- The Langfuse stack needs about 4 cores and **16 GiB RAM**. Raise Docker Desktop's memory limit on Windows accordingly.
- `OTEL_EXPORTER_OTLP_HEADERS` value encoding (a space in `Basic <b64>` may need to be written `%20`) is unverified. Phase 1 checks it.
- ADK warns that its span names and attributes may change between releases.
- `CAPTURE_MESSAGE_CONTENT` sends prompts, sample rows and SQL to Langfuse. That's fine for a local self-hosted instance, but don't point it at a shared instance with production data.
- HNSW caps out at 2000 dims, which is fine for bge-small (384).
- Recommend that the source DSN use a read-only role. The ReadOnly transaction is the second layer of protection.

## Skipped (add when needed)
- No auth on `/review/`; it is a local tool. Add `launcher.Config.Authenticator` before exposing it.
- High-cardinality values (names, IDs) are not embedded. The future chat agent should look them up via `pg_trgm` or full-text search on the source DB.
- Docs: no OCR, and DOCX tables are not supported.

## Verification (per phase)
- Each phase ends with:
  - `go vet ./... && go test ./...`;
  - the phase's *User validates* checklist, driven through `/review/` and `/ui/`.
- The user's manual sign-off is required before the next phase starts.
- Tests:
  - `Chunk` size/overlap;
  - DOCX extraction from an in-test zip;
  - `runReadOnly`/`ValidateSQL` reject non-SELECT statements (no DB needed). When `SOURCE_DATABASE_URL` is set, a good query passes, a bad column fails, and a table-argument tool rejects an excluded or unknown table.
