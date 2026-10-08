# Progress

## Status
- **Current phase:** 1. Foundation and connectivity
- **State:** validated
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
- [ ] not started

### Phase 3: Description agent + HITL
- [ ] not started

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

## Open questions / blockers
- Docker Desktop has about 8 GB RAM, below Langfuse's recommended 16 GiB. It runs for now; raise it if Langfuse or ClickHouse get OOM-killed.
