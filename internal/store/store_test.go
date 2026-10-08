package store

import (
	"context"
	"os"
	"testing"
)

// Needs the docker-compose stack: VECTOR_DATABASE_URL and EMBED_* set, else skipped.
func TestReplaceSourceAndSearch(t *testing.T) {
	dsn, base := os.Getenv("VECTOR_DATABASE_URL"), os.Getenv("EMBED_BASE_URL")
	if dsn == "" || base == "" {
		t.Skip("VECTOR_DATABASE_URL / EMBED_BASE_URL not set")
	}
	ctx := context.Background()
	s, err := Open(ctx, dsn, NewEmbedder(base, os.Getenv("EMBED_API_KEY"), os.Getenv("EMBED_MODEL")))
	if err != nil {
		t.Fatal(err)
	}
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
