CREATE EXTENSION IF NOT EXISTS vector;
CREATE SCHEMA IF NOT EXISTS rag;

-- One row per source table; drives the review workflow.
CREATE TABLE IF NOT EXISTS rag.tables (
  name       text PRIMARY KEY,
  included   boolean NOT NULL DEFAULT true,
  info       jsonb NOT NULL,
  doc        jsonb,
  qa_pairs   jsonb,
  status     text NOT NULL DEFAULT 'new'
    CHECK (status IN ('new','described','doc_approved','qa_ready','approved','loaded')),
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- Human answers, reused as context for later LLM calls.
CREATE TABLE IF NOT EXISTS rag.glossary (
  id      bigserial PRIMARY KEY,
  scope   text NOT NULL,
  term    text NOT NULL,
  meaning text NOT NULL,
  UNIQUE (scope, term)
);

CREATE TABLE IF NOT EXISTS rag.embeddings (
  id         bigserial PRIMARY KEY,
  kind       text NOT NULL CHECK (kind IN ('table','column','value','qa_pair','doc_chunk')),
  source     text NOT NULL,
  content    text NOT NULL,
  metadata   jsonb NOT NULL DEFAULT '{}',
  embedding  vector(__DIM__) NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS embeddings_hnsw ON rag.embeddings USING hnsw (embedding vector_cosine_ops);
CREATE INDEX IF NOT EXISTS embeddings_kind_source ON rag.embeddings (kind, source);
