package sqlingest

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"ingestion-adk/internal/store"
)

func TestCheckSelect(t *testing.T) {
	for _, ok := range []string{"select 1", " SELECT\n1 ;", "WITH x AS (SELECT 1) SELECT * FROM x"} {
		if _, err := checkSelect(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "DELETE FROM orders", "insert into t values (1)", "selectx", "VACUUM", "-- c\nDROP TABLE t"} {
		if _, err := checkSelect(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPreviewLimit(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT a FROM t LIMIT 20":            true,
		"SELECT a FROM t\nlimit 20 ;\n":       true,
		"SELECT a FROM t ORDER BY a LIMIT 5":  false,
		"SELECT a FROM t LIMIT 200":           false,
		"SELECT * FROM (SELECT a LIMIT 20) q": false,
	} {
		if got := previewLimit.MatchString(sql); got != want {
			t.Errorf("%q: previewLimit = %v, want %v", sql, got, want)
		}
	}
}

func TestTextToolCalls(t *testing.T) {
	resp := &model.LLMResponse{Content: genai.NewContentFromText("Let me look.\n<function=run_sql>\n<parameter=sql>\nSELECT 1\n</parameter>\n</function>\n<function=search_knowledge> <parameter=query> x </parameter> <parameter=k> 5 </parameter> </function>", genai.RoleModel)}
	out, _ := textToolCalls(nil, resp, nil)
	if out == nil || len(out.Content.Parts) != 3 || out.Content.Parts[0].Text != "Let me look." {
		t.Fatalf("textToolCalls = %+v", out)
	}
	sql, search := out.Content.Parts[1].FunctionCall, out.Content.Parts[2].FunctionCall
	if sql.Name != "run_sql" || sql.Args["sql"] != "SELECT 1" || sql.ID == "" {
		t.Errorf("run_sql call = %+v", sql)
	}
	if search.Name != "search_knowledge" || search.Args["query"] != "x" || search.Args["k"] != float64(5) {
		t.Errorf("search call = %+v", search)
	}
	if out, _ := textToolCalls(nil, &model.LLMResponse{Content: genai.NewContentFromText("plain answer", genai.RoleModel)}, nil); out != nil {
		t.Errorf("plain text rewritten: %+v", out)
	}
}

func TestValueMeaning(t *testing.T) {
	notes := []string{"Order status code. Values: 1=new, 2=shipped, 9=cancelled; 19 is unused.", "'Fast moving' = sells quickly"}
	for value, want := range map[string]string{
		"9":           "9=cancelled",
		"19":          "19 is unused.",
		"2":           "2=shipped",
		"fast moving": "'Fast moving' = sells quickly",
		"3":           "",
		"new":         "Values: 1=new",
	} {
		if got := valueMeaning(value, notes); got != want {
			t.Errorf("valueMeaning(%q) = %q, want %q", value, got, want)
		}
	}
	if got := valueMeaning("4", []string{"values: 2, 4, 6"}); got != "" {
		t.Errorf("bare value in a list got meaning %q", got)
	}
}

// Needs a source DB with at least 2 tables in schema public: SOURCE_DATABASE_URL set, else skipped.
// DB-agnostic: uses whatever tables introspection finds.
func TestSourceDB(t *testing.T) {
	dsn := os.Getenv("SOURCE_DATABASE_URL")
	if dsn == "" {
		t.Skip("SOURCE_DATABASE_URL not set")
	}
	ctx := context.Background()
	src, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	infos, err := Introspect(ctx, src, "public")
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) < 2 {
		t.Fatalf("need at least 2 tables in public, got %d", len(infos))
	}
	scope := map[string]store.TableInfo{}
	for _, in := range infos {
		scope[in.Name()] = in
		if len(in.Samples.Rows) > sampleRows {
			t.Errorf("%s: %d sample rows, want at most %d", in.Name(), len(in.Samples.Rows), sampleRows)
		}
	}
	tbl := pgx.Identifier{infos[0].Schema, infos[0].Table}.Sanitize()
	excluded := infos[1]
	delete(scope, excluded.Name())
	if _, err := lookup(scope, excluded.Name()); err == nil {
		t.Error("lookup accepted an excluded table")
	}

	if _, err := runReadOnly(ctx, src, scope, "SELECT 1 FROM "+tbl+";"); err != nil {
		t.Errorf("good query: %v", err)
	}
	rows, err := runReadOnly(ctx, src, scope, "SELECT g, g * 2 AS d FROM generate_series(1, 30) g")
	if err != nil || len(rows.Rows) != maxRows || !rows.Truncated || rows.TotalRows != 30 || len(rows.Columns) != 2 {
		t.Errorf("truncation: %+v, %v", rows, err)
	}
	if _, err := runReadOnly(ctx, src, scope, "SELECT nope FROM "+tbl); err == nil || !strings.Contains(err.Error(), "at character 8") {
		t.Errorf("bad column: want error at character 8, got %v", err)
	}
	ex := pgx.Identifier{excluded.Schema, excluded.Table}.Sanitize()
	if _, err := runReadOnly(ctx, src, scope, "SELECT count(*) FROM "+ex); err == nil || !strings.Contains(err.Error(), "excluded") {
		t.Errorf("excluded table: got %v", err)
	}
	for _, write := range []string{
		"WITH d AS (DELETE FROM " + tbl + " RETURNING 1) SELECT * FROM d",
		"SELECT 1; DELETE FROM " + tbl,
	} {
		if _, err := runReadOnly(ctx, src, scope, write); err == nil {
			t.Errorf("write accepted: %q", write)
		}
	}
}

// submitLLM answers every request with a submit_doc call and counts the requests.
type submitLLM struct{ calls int }

func (*submitLLM) Name() string { return "fake" }
func (m *submitLLM) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	m.calls++
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
			ID: fmt.Sprint("c", m.calls), Name: "submit_doc", Args: map[string]any{"description": "d", "columns": []any{}}}}}}}, nil)
	}
}

func TestSubmitCap(t *testing.T) {
	run := func(check func(context.Context, docArgs) error) (*submitLLM, string, error) {
		llm := &submitLLM{}
		submit, err := submitTool("submit_doc", "submit", check)
		if err != nil {
			t.Fatal(err)
		}
		a, err := llmagent.New(llmagent.Config{Name: "a", Model: llm, Tools: []tool.Tool{submit}})
		if err != nil {
			t.Fatal(err)
		}
		out, err := runAgent(context.Background(), a, map[string]any{}, "go")
		return llm, out, err
	}

	llm, _, err := run(func(context.Context, docArgs) error { return errors.New("bad") })
	if err == nil || llm.calls != maxSubmitFails {
		t.Errorf("always failing: err=%v calls=%d, want error after %d calls", err, llm.calls, maxSubmitFails)
	}

	n := 0
	llm, out, err := run(func(context.Context, docArgs) error {
		if n++; n == 1 {
			return errors.New("bad")
		}
		return nil
	})
	if err != nil || out == "" || llm.calls != 2 {
		t.Errorf("fail then pass: out=%q err=%v calls=%d, want output after 2 calls", out, err, llm.calls)
	}
}
