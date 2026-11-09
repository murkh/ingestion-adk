# ingestion-adk

Go ingestion pipeline built on [Google ADK for Go](https://github.com/google/adk-go). It builds a pgvector knowledge base that a later step uses for text-to-SQL and unstructured RAG. Ambiguities are resolved by a human through the review UI.

- Design: [docs/PLAN.md](docs/PLAN.md)
- Status: [PROGRESS.md](PROGRESS.md)

## Prerequisites
- Go 1.26+
- Docker Desktop.
- An OpenAI-compatible Chat Completions endpoint whose model supports **tool calling** and **`response_format` json_schema**.

## Run
```sh
git config core.hooksPath .githooks   # pre-commit: caps Go files at 5000 tokens
cp .env.example .env            # then set LLM_BASE_URL / LLM_API_KEY / LLM_MODEL
docker compose up -d            # pgvector, TEI (downloads the model on first start)
go run ./cmd/server web api webui review
```

On Apple Silicon, TEI can run natively on Metal instead of in Docker. Start only the DB with `docker compose up -d pgvector`, then run `brew install text-embeddings-inference && text-embeddings-router --model-id BAAI/bge-small-en-v1.5 --port 8081 --hostname 127.0.0.1`. It keeps the same URL and `.env`.

Tracing is optional. To enable it, run `docker compose --profile phoenix up -d` and uncomment the `PHOENIX_URL` / `OTEL_*` lines in `.env`. The `phoenix-seed` one-shot registers the `LLM_*` endpoint as Playground provider `bedrock-mantle` and every model it serves, priced from the public AWS price list; re-run with `docker compose --profile phoenix run --rm phoenix-seed`.

| URL | What |
|---|---|
| http://localhost:8080/review/ | Review pages: health, tables (introspection, include/exclude), table docs (describe, answer questions, approve), Q→SQL pairs (generate, validate, repair, approve), Load approved into pgvector, document ingest (PDF/DOCX/HTML/TXT/MD/URL), search tester |
| http://localhost:8080/ui/ | ADK web UI: chat with agents, events, state |
| http://localhost:6006 | Arize Phoenix, `phoenix` profile only (no login) |
| http://localhost:8081 | TEI embeddings (`BAAI/bge-small-en-v1.5`, 384 dims) |

Demo source DB: `postgres://source_ro:source_ro@localhost:5432/source`. It is read-only and seeded from `docker/initdb/seed/source-seed.sql`. Seeding only runs when the `pgvector_data` volume is first created. Reseed with `docker compose down -v`, which wipes **all** volumes, including Phoenix data.

## Test
```sh
go vet ./... && go test ./...   # DB/TEI-backed tests skip unless SOURCE_DATABASE_URL, VECTOR_DATABASE_URL and EMBED_* are set
```

## Eval
Runs the assistant over question files and grades its SQL against `expected_sql`. It needs `.env` and the running stack. Results go to `eval-out/`.
```sh
go run ./cmd/eval -label myrun                              # default questions: wms3pl-corrected/*.yaml
go run ./cmd/eval -q 'bird/bird.jsonl' -label bird -j 4     # other question set, 4 cases at once
go run ./cmd/eval -check                                    # validate expected SQL only, no agent
go run ./cmd/eval -h                                        # all flags (-only, -rescore, -merge, -platform-ruler, ...)
```
