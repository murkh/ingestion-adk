// Package store owns the pgvector database: schema, embeddings, and the rag.* tables.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/pgvector/pgvector-go"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

//go:embed schema.sql
var schemaSQL string

const embedBatch = 32 // TEI's default --max-client-batch-size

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

// QueryPrefix is the query instruction BAAI/bge-*-en-v1.5 models expect on retrieval queries (not on passages).
const QueryPrefix = "Represent this sentence for searching relevant passages: "

// Kinds are all rag.embeddings kinds.
var Kinds = []string{"table", "column", "value", "qa_pair", "doc_chunk"}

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

// KindCounts returns the number of rag.embeddings rows per kind.
func (s *Store) KindCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT kind, count(*) FROM rag.embeddings GROUP BY kind`)
	if err != nil {
		return nil, err
	}
	m := map[string]int64{}
	var k string
	var n int64
	_, err = pgx.ForEachRow(rows, []any{&k, &n}, func() error { m[k] = n; return nil })
	return m, err
}

type SourceCount struct {
	Source   string
	Count    int64
	LoadedAt time.Time
}

// SourceCounts lists the sources of one kind with their record counts.
func (s *Store) SourceCounts(ctx context.Context, kind string) ([]SourceCount, error) {
	rows, err := s.Pool.Query(ctx, `SELECT source, count(*), max(created_at) FROM rag.embeddings
		WHERE kind = $1 GROUP BY source ORDER BY source`, kind)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[SourceCount])
}

// SourceRecords returns the records of one kind and source in insertion order.
func (s *Store) SourceRecords(ctx context.Context, kind, source string) ([]Record, error) {
	rows, err := s.Pool.Query(ctx, `SELECT kind, content, metadata FROM rag.embeddings
		WHERE kind = $1 AND source = $2 ORDER BY id`, kind, source)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Record])
}

// TableInfo is the deterministic introspection of one source table (rag.tables.info).
type TableInfo struct {
	Schema      string       `json:"schema"`
	Table       string       `json:"table"`
	Comment     string       `json:"comment,omitempty"`
	RowEstimate int64        `json:"row_estimate"`
	Columns     []Column     `json:"columns"`
	PrimaryKey  []string     `json:"primary_key,omitempty"`
	ForeignKeys []ForeignKey `json:"foreign_keys,omitempty"`
	Samples     Rows         `json:"samples"`
}

func (t TableInfo) Name() string { return t.Schema + "." + t.Table }

type Column struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Nullable bool   `json:"nullable"`
	Default  string `json:"default,omitempty"`
	Comment  string `json:"comment,omitempty"`
	// Values lists every distinct non-null value (most frequent first) when the column is low-cardinality.
	Values []Value `json:"values,omitempty"`
}

type Value struct {
	Value string `json:"value"`
	Count int64  `json:"count"`
}

type ForeignKey struct {
	Columns    []string `json:"columns"`
	RefTable   string   `json:"ref_table"`
	RefColumns []string `json:"ref_columns"`
}

// Rows is a query result with every value in Postgres text form (nil = NULL).
type Rows struct {
	Columns   []string    `json:"columns"`
	Rows      [][]*string `json:"rows"`
	Truncated bool        `json:"truncated,omitempty"`
	TotalRows int         `json:"total_rows,omitempty"` // full result size, set when a query result is truncated
}

// TableDoc is a table's documentation (rag.tables.doc): the describer's output plus the questions it
// raised via ask_human, with the human answers.
type TableDoc struct {
	Description string      `json:"description"`
	Columns     []ColumnDoc `json:"columns"`
	Questions   []Question  `json:"questions,omitempty"`
}

type ColumnDoc struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type Question struct {
	Column   string `json:"column,omitempty"` // empty = table-level
	Question string `json:"question"`
	Guess    string `json:"guess,omitempty"`
	Answer   string `json:"answer,omitempty"`
}

type GlossaryEntry struct {
	Scope   string `json:"scope"` // "schema.table" or "schema.table.column"
	Term    string `json:"term"`
	Meaning string `json:"meaning"`
}

// QAPair is one question→SQL pair (an element of rag.tables.qa_pairs). Valid, Error and Preview come
// from the last ValidateSQL run; Repairs lists the versions sql_repair replaced, oldest first.
type QAPair struct {
	Question string   `json:"question"`
	SQL      string   `json:"sql"`
	Valid    bool     `json:"valid"`
	Error    string   `json:"error,omitempty"`
	Preview  Rows     `json:"preview"`
	Repairs  []Repair `json:"repairs,omitempty"`
	Approved bool     `json:"approved"`
}

// Repair is a replaced SQL version, the validation error it had and the agent's explanation of the fix.
type Repair struct {
	SQL   string `json:"sql"`
	Error string `json:"error"`
	Fix   string `json:"fix"`
}

type Table struct {
	Name      string
	Included  bool
	Info      TableInfo
	Doc       *TableDoc
	QAPairs   []QAPair
	Status    string
	UpdatedAt time.Time
}

// UpsertTableInfos stores fresh introspection results, keeping each table's included flag, doc, qa_pairs and status.
func (s *Store) UpsertTableInfos(ctx context.Context, infos []TableInfo) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		for _, info := range infos {
			if _, err := tx.Exec(ctx, `INSERT INTO rag.tables (name, info) VALUES ($1, $2)
				ON CONFLICT (name) DO UPDATE SET info = EXCLUDED.info, updated_at = now()`, info.Name(), info); err != nil {
				return fmt.Errorf("upsert %s: %w", info.Name(), err)
			}
		}
		return nil
	})
}

func (s *Store) Tables(ctx context.Context) ([]Table, error) {
	rows, err := s.Pool.Query(ctx, `SELECT name, included, info, doc, qa_pairs, status, updated_at FROM rag.tables ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Table])
}

// Table returns one rag.tables row; pgx.ErrNoRows if it does not exist.
func (s *Store) Table(ctx context.Context, name string) (Table, error) {
	rows, err := s.Pool.Query(ctx, `SELECT name, included, info, doc, qa_pairs, status, updated_at FROM rag.tables WHERE name = $1`, name)
	if err != nil {
		return Table{}, err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Table])
}

// updateTable runs one UPDATE on rag.tables WHERE name = $1 and fails if the table does not exist.
func (s *Store) updateTable(ctx context.Context, set, name string, args ...any) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE rag.tables SET `+set+`, updated_at = now() WHERE name = $1`, append([]any{name}, args...)...)
	if err == nil && tag.RowsAffected() != 1 {
		err = fmt.Errorf("table %q not found", name)
	}
	return err
}

func (s *Store) SetIncluded(ctx context.Context, name string, included bool) error {
	return s.updateTable(ctx, `included = $2`, name, included)
}

func (s *Store) SetStatus(ctx context.Context, name, status string) error {
	return s.updateTable(ctx, `status = $2`, name, status)
}

// ResetQuestions drops the doc's questions before a describe run; answered ones live on in the glossary.
func (s *Store) ResetQuestions(ctx context.Context, name string) error {
	return s.updateTable(ctx, `doc = doc - 'questions'`, name)
}

// AddQuestion appends a question to the table's doc (creating the doc if needed).
func (s *Store) AddQuestion(ctx context.Context, name string, q Question) error {
	return s.updateTable(ctx, `doc = jsonb_set(coalesce(doc, '{}'), '{questions}',
		coalesce(doc->'questions', '[]') || jsonb_build_array($2::jsonb))`, name, q)
}

// SaveDescription stores a describer result (status described), keeping the questions raised during the run.
func (s *Store) SaveDescription(ctx context.Context, name string, doc TableDoc) error {
	doc.Questions = nil
	return s.updateTable(ctx, `status = 'described',
		doc = $2::jsonb || jsonb_build_object('questions', coalesce(doc->'questions', '[]'))`, name, doc)
}

// SaveQAPairs replaces the table's Q→SQL pairs and sets its status (qa_ready or approved).
func (s *Store) SaveQAPairs(ctx context.Context, name, status string, pairs []QAPair) error {
	return s.updateTable(ctx, `qa_pairs = $2, status = $3`, name, pairs, status)
}

// SaveDoc stores a human-edited doc and upserts every answered question into the glossary
// (scope = table, or table.column for column questions; term = question; meaning = answer).
func (s *Store) SaveDoc(ctx context.Context, name string, doc TableDoc) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE rag.tables SET doc = $2, updated_at = now() WHERE name = $1`, name, doc)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("table %q not found", name)
		}
		for _, q := range doc.Questions {
			if q.Answer == "" {
				continue
			}
			scope := name
			if q.Column != "" {
				scope += "." + q.Column
			}
			if _, err := tx.Exec(ctx, `INSERT INTO rag.glossary (scope, term, meaning) VALUES ($1, $2, $3)
				ON CONFLICT (scope, term) DO UPDATE SET meaning = EXCLUDED.meaning`, scope, q.Question, q.Answer); err != nil {
				return err
			}
		}
		return nil
	})
}

// Glossary returns the entries for scope, everything under it (a table's columns) and above it
// (the table, when scope is a column).
func (s *Store) Glossary(ctx context.Context, scope string) ([]GlossaryEntry, error) {
	rows, err := s.Pool.Query(ctx, `SELECT scope, term, meaning FROM rag.glossary
		WHERE scope = $1 OR starts_with(scope, $1 || '.') OR starts_with($1, scope || '.') ORDER BY scope, id`, scope)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[GlossaryEntry])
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
