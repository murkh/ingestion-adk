// Package store owns the pgvector database: schema, embeddings, and the rag.* tables.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/pgvector/pgvector-go"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

//go:embed schema.sql
var schemaSQL string

const embedBatch = 64

// Embedder calls an OpenAI-compatible /embeddings endpoint (TEI in local dev).
type Embedder struct {
	client openai.Client
	Model  string
}

func NewEmbedder(baseURL, apiKey, model string) *Embedder {
	return &Embedder{
		client: openai.NewClient(option.WithBaseURL(baseURL), option.WithAPIKey(apiKey)),
		Model:  model,
	}
}

func (e *Embedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += embedBatch {
		batch := texts[start:min(start+embedBatch, len(texts))]
		resp, err := e.client.Embeddings.New(ctx, openai.EmbeddingNewParams{
			Model: openai.EmbeddingModel(e.Model),
			Input: openai.EmbeddingNewParamsInputUnion{OfArrayOfStrings: batch},
		})
		if err != nil {
			return nil, fmt.Errorf("embed: %w", err)
		}
		if len(resp.Data) != len(batch) {
			return nil, fmt.Errorf("embed: got %d vectors for %d inputs", len(resp.Data), len(batch))
		}
		vecs := make([][]float32, len(batch))
		for _, d := range resp.Data {
			if d.Index < 0 || int(d.Index) >= len(batch) {
				return nil, fmt.Errorf("embed: response index %d out of range", d.Index)
			}
			v := make([]float32, len(d.Embedding))
			for i, f := range d.Embedding {
				v[i] = float32(f)
			}
			vecs[d.Index] = v
		}
		out = append(out, vecs...)
	}
	return out, nil
}

type Store struct {
	Pool *pgxpool.Pool
	Emb  *Embedder
	Dim  int
}

// Open probes the embedding dimension, applies the schema, and fails if the
// existing embeddings column was created for a different dimension.
func Open(ctx context.Context, dsn string, emb *Embedder) (*Store, error) {
	probe, err := emb.Embed(ctx, []string{"dim"})
	if err != nil {
		return nil, fmt.Errorf("probe embedding model %q: %w", emb.Model, err)
	}
	dim := len(probe[0])

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect vector db: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, strings.ReplaceAll(schemaSQL, "__DIM__", strconv.Itoa(dim))); err != nil {
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	var colDim int
	err = conn.QueryRow(ctx, `SELECT atttypmod FROM pg_attribute
		WHERE attrelid = 'rag.embeddings'::regclass AND attname = 'embedding'`).Scan(&colDim)
	if err != nil {
		return nil, fmt.Errorf("read embedding column dim: %w", err)
	}
	if colDim != dim {
		return nil, fmt.Errorf("rag.embeddings.embedding is vector(%d) but model %q returns %d dims; re-create the table or switch models", colDim, emb.Model, dim)
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { return pgxvec.RegisterTypes(ctx, c) }
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &Store{Pool: pool, Emb: emb, Dim: dim}, nil
}

type Record struct {
	Kind     string
	Content  string
	Metadata map[string]any
}

// ReplaceSource atomically swaps all rows of the given kinds for source, so re-ingest is idempotent.
func (s *Store) ReplaceSource(ctx context.Context, source string, kinds []string, recs []Record) error {
	texts := make([]string, len(recs))
	for i, r := range recs {
		texts[i] = r.Content
	}
	vecs, err := s.Emb.Embed(ctx, texts)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM rag.embeddings WHERE source = $1 AND kind = ANY($2)`, source, kinds); err != nil {
			return err
		}
		rows := make([][]any, len(recs))
		for i, r := range recs {
			md := r.Metadata
			if md == nil {
				md = map[string]any{}
			}
			md["embed_model"] = s.Emb.Model
			rows[i] = []any{r.Kind, source, r.Content, md, pgvector.NewVector(vecs[i])}
		}
		_, err := tx.CopyFrom(ctx, pgx.Identifier{"rag", "embeddings"},
			[]string{"kind", "source", "content", "metadata", "embedding"}, pgx.CopyFromRows(rows))
		return err
	})
}

type Hit struct {
	Kind     string
	Source   string
	Content  string
	Metadata map[string]any
	Distance float64
}

// Search embeds query (callers add any model-specific query prefix) and returns the k nearest rows of the given kinds.
func (s *Store) Search(ctx context.Context, query string, kinds []string, k int) ([]Hit, error) {
	if len(kinds) == 0 {
		return nil, errors.New("search: at least one kind required")
	}
	v, err := s.Emb.Embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT kind, source, content, metadata, embedding <=> $1 AS d
		FROM rag.embeddings WHERE kind = ANY($2) ORDER BY d LIMIT $3`, pgvector.NewVector(v[0]), kinds, k)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Hit, error) {
		var h Hit
		err := r.Scan(&h.Kind, &h.Source, &h.Content, &h.Metadata, &h.Distance)
		return h, err
	})
}

type Health struct {
	TableCounts map[string]int64
}

// Health reports row counts of the rag.* tables (also proves the DB is reachable).
func (s *Store) Health(ctx context.Context) (Health, error) {
	h := Health{TableCounts: map[string]int64{}}
	for _, t := range []string{"tables", "glossary", "embeddings"} {
		var n int64
		if err := s.Pool.QueryRow(ctx, "SELECT count(*) FROM rag."+t).Scan(&n); err != nil {
			return h, err
		}
		h.TableCounts["rag."+t] = n
	}
	return h, nil
}
