package store

import (
	"context"
	"os"
	"testing"
)

// Needs the docker-compose stack: VECTOR_DATABASE_URL and EMBED_* set, else skipped.
func open(t *testing.T) *Store {
	dsn, base := os.Getenv("VECTOR_DATABASE_URL"), os.Getenv("EMBED_BASE_URL")
	if dsn == "" || base == "" {
		t.Skip("VECTOR_DATABASE_URL / EMBED_BASE_URL not set")
	}
	s, err := Open(context.Background(), dsn, NewEmbedder(base, os.Getenv("EMBED_API_KEY"), os.Getenv("EMBED_MODEL")))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A describe run: questions raised mid-run survive SaveDescription; answers reach the glossary,
// and Glossary(table) returns table + column entries but not a sibling table's.
func TestDocAndGlossary(t *testing.T) {
	s, ctx := open(t), context.Background()
	const tbl, other = "zz_test.orders", "zz_test.orders_x"
	cleanup := func() {
		s.Pool.Exec(ctx, `DELETE FROM rag.tables WHERE name IN ($1, $2)`, tbl, other)
		s.Pool.Exec(ctx, `DELETE FROM rag.glossary WHERE scope LIKE 'zz_test.%'`)
	}
	cleanup()
	t.Cleanup(cleanup)
	if err := s.UpsertTableInfos(ctx, []TableInfo{{Schema: "zz_test", Table: "orders"}}); err != nil {
		t.Fatal(err)
	}
	s.Pool.Exec(ctx, `INSERT INTO rag.glossary (scope, term, meaning) VALUES ($1, 'q', 'm')`, other)

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.ResetQuestions(ctx, tbl))
	must(s.AddQuestion(ctx, tbl, Question{Column: "stat_cd", Question: "What does 9 mean?", Guess: "cancelled"}))
	must(s.AddQuestion(ctx, tbl, Question{Question: "Is this the live table?"}))
	must(s.SaveDescription(ctx, tbl, TableDoc{Description: "Orders", Columns: []ColumnDoc{{Name: "stat_cd", Description: "status"}},
		Questions: []Question{{Question: "dropped: questions come only from ask_human"}}}))

	got, err := s.Table(ctx, tbl)
	must(err)
	if got.Status != "described" || got.Doc == nil || got.Doc.Description != "Orders" || len(got.Doc.Questions) != 2 {
		t.Fatalf("after SaveDescription: status %s, doc %+v", got.Status, got.Doc)
	}
	doc := *got.Doc
	doc.Questions[0].Answer = "cancelled"
	must(s.SaveDoc(ctx, tbl, doc))

	gl, err := s.Glossary(ctx, tbl)
	must(err)
	if len(gl) != 1 || gl[0].Scope != tbl+".stat_cd" || gl[0].Meaning != "cancelled" {
		t.Fatalf("Glossary(table) = %+v", gl)
	}
	if gl, _ = s.Glossary(ctx, tbl+".stat_cd"); len(gl) != 1 {
		t.Fatalf("Glossary(column) = %+v", gl)
	}

	must(s.ResetQuestions(ctx, tbl))
	if got, _ = s.Table(ctx, tbl); len(got.Doc.Questions) != 0 || got.Doc.Description != "Orders" {
		t.Fatalf("after ResetQuestions: %+v", got.Doc)
	}

	if got.QAPairs != nil {
		t.Fatalf("new table has pairs: %+v", got.QAPairs)
	}
	must(s.SaveQAPairs(ctx, tbl, "qa_ready", []QAPair{{Question: "How many?", SQL: "SELECT 1", Valid: true,
		Repairs: []Repair{{SQL: "SELECT x", Error: "no column x", Fix: "use 1"}}}}))
	if got, _ = s.Table(ctx, tbl); got.Status != "qa_ready" || len(got.QAPairs) != 1 || got.QAPairs[0].Repairs[0].Fix != "use 1" {
		t.Fatalf("after SaveQAPairs: status %s, pairs %+v", got.Status, got.QAPairs)
	}
}

func TestReplaceSourceAndSearch(t *testing.T) {
	s, ctx := open(t), context.Background()
	const src = "test://store_test"
	t.Cleanup(func() { s.Pool.Exec(ctx, `DELETE FROM rag.embeddings WHERE source = $1`, src) })

	recs := []Record{
		{Kind: "doc_chunk", Content: "Orders are shipped within two business days."},
		{Kind: "doc_chunk", Content: "Our office cat is named Pixel."},
	}
	for range 2 { // second run must replace, not duplicate
		if err := s.ReplaceSource(ctx, src, []string{"doc_chunk"}, recs); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	s.Pool.QueryRow(ctx, `SELECT count(*) FROM rag.embeddings WHERE source = $1`, src).Scan(&n)
	if n != 2 {
		t.Fatalf("want 2 rows after re-ingest, got %d", n)
	}

	hits, err := s.Search(ctx, "how long does shipping take", []string{"doc_chunk"}, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Source == src {
			if h.Content != recs[0].Content {
				t.Fatalf("expected shipping chunk ranked first among test rows, got %q", h.Content)
			}
			return
		}
	}
	t.Fatal("test rows not found in search results")
}
