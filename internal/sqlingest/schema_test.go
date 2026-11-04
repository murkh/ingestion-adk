package sqlingest

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"ingestion-adk/internal/store"
)

func TestAssembleCard(t *testing.T) {
	if got := assembleCard(nil, nil, nil); got != "" {
		t.Errorf("empty card = %q", got)
	}
	big := strings.Repeat("x", cardTokens*4/2) // two of these exceed the budget
	got := assembleCard([]string{"t1 " + big, "t2 " + big, "t3"}, []string{"Q: q\nSQL: s"}, nil)
	if !strings.Contains(got, "t1 ") || strings.Contains(got, "t2 ") || strings.Contains(got, "t3") ||
		!strings.Contains(got, "<examples>\nQ: q\nSQL: s\n</examples>") || strings.Contains(got, "<documents>") {
		t.Errorf("budget should drop the lowest-ranked tables only, got %d bytes:\n%.200s", len(got), got)
	}
}

func TestPruneHistory(t *testing.T) {
	resp := func(id string) *genai.Content {
		return &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
			ID: id, Name: "run_sql", Response: map[string]any{"rows": "lots"}}}}}
	}
	in := []*genai.Content{
		genai.NewContentFromText("q1", genai.RoleUser),
		{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "run_sql"}}}},
		resp("c1"),
		genai.NewContentFromText("answer 1", genai.RoleModel),
		genai.NewContentFromText("q2", genai.RoleUser),
		resp("c2"),
	}
	out := pruneHistory(in)
	if r := out[2].Parts[0].FunctionResponse; r.ID != "c1" || r.Name != "run_sql" || r.Response["pruned"] == nil {
		t.Errorf("old response not stubbed: %+v", r)
	}
	if in[2].Parts[0].FunctionResponse.Response["rows"] != "lots" {
		t.Error("input was mutated")
	}
	if out[5] != in[5] || out[1] != in[1] || out[3] != in[3] {
		t.Error("current-turn response, calls and answers must be kept as is")
	}
	if lastUserText(in) != 4 {
		t.Errorf("lastUserText = %d, want 4", lastUserText(in))
	}
}

func TestBudgetHistory(t *testing.T) {
	resp := func(id string) *genai.Content {
		return &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
			ID: id, Name: "run_sql", Response: map[string]any{"rows": strings.Repeat("x", 4000)}}}}}
	}
	in := []*genai.Content{
		genai.NewContentFromText("q", genai.RoleUser),
		resp("c1"), resp("c2"), resp("c3"),
	}
	// three responses are ~3000 tokens; the budget fits two stubs plus one full response only
	out, err := budgetHistory(in, 1500)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"c1", "c2"} {
		if r := out[i+1].Parts[0].FunctionResponse; r.ID != id || r.Name != "run_sql" || r.Response["pruned"] == nil {
			t.Errorf("response %s not stubbed: %+v", id, r)
		}
	}
	if out[3] != in[3] {
		t.Error("newest response should be kept once under budget")
	}
	if in[1].Parts[0].FunctionResponse.Response["rows"] == nil {
		t.Error("input was mutated")
	}
	if out, err := budgetHistory(in, 100000); err != nil || out[1] != in[1] || out[3] != in[3] {
		t.Errorf("under budget must be untouched: %v", err)
	}
	if _, err := budgetHistory([]*genai.Content{genai.NewContentFromText(strings.Repeat("x", 4000), genai.RoleUser)}, 100); err == nil {
		t.Error("want error when only text exceeds the budget")
	}
}

func TestClearToolUses(t *testing.T) {
	resp := func(id, name string) *genai.Content {
		return &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
			ID: id, Name: name, Response: map[string]any{"rows": "lots"}}}}}
	}
	call := &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "run_sql"}}}}
	in := []*genai.Content{genai.NewContentFromText("q", genai.RoleUser), call, resp("d", "describe_table")}
	for i := range 8 {
		in = append(in, resp(fmt.Sprint("r", i), "run_sql"))
	}
	if out, err := clearToolUses(in, 100000, 5, clearExclude); err != nil || out[3] != in[3] {
		t.Errorf("under trigger must be untouched: %v", err)
	}
	out, err := clearToolUses(in, 1, 5, clearExclude)
	if err != nil {
		t.Fatal(err)
	}
	for i := 3; i < 11; i++ {
		r := out[i].Parts[0].FunctionResponse
		if stubbed := r.Response["pruned"] != nil; stubbed != (i < 6) || r.ID != fmt.Sprint("r", i-3) || r.Name != "run_sql" {
			t.Errorf("content %d: stubbed=%v id=%s, want stubbed only for the 3 oldest", i, stubbed, r.ID)
		}
	}
	if out[2] != in[2] || out[1] != in[1] || out[0] != in[0] {
		t.Error("excluded response, calls and text must be kept as is")
	}
	if in[3].Parts[0].FunctionResponse.Response["rows"] == nil {
		t.Error("input was mutated")
	}
}

func TestTruncTo(t *testing.T) {
	if got := truncTo("a  b\nc", 10); got != "a b c" {
		t.Errorf("got %q", got)
	}
	if got := truncTo("abcdefghij", 5); got != "abcd…" {
		t.Errorf("got %q", got)
	}
}

func TestRenderTable(t *testing.T) {
	var many []store.Value
	for i := range 22 {
		many = append(many, store.Value{Value: fmt.Sprint(i), Count: int64(100 - i)})
	}
	info := store.TableInfo{Schema: "wms", Table: "orders", Comment: "db comment", RowEstimate: 2100,
		Columns: []store.Column{
			{Name: "id", Type: "bigint"},
			{Name: "cust_id", Type: "integer", Comment: "customer"},
			{Name: "status", Type: "text", Values: []store.Value{{Value: "A", Count: 2000}, {Value: strings.Repeat("x", 60), Count: 100}}},
			{Name: "zone", Type: "integer", Values: many},
		},
		PrimaryKey:  []string{"id"},
		ForeignKeys: []store.ForeignKey{{Columns: []string{"cust_id"}, RefTable: "wms.customers", RefColumns: []string{"id"}}},
		Samples:     store.Rows{Columns: []string{"id"}},
	}
	doc := &store.TableDoc{Description: "Customer orders.",
		Columns: []store.ColumnDoc{{Name: "status", Description: strings.Repeat("long ", 12)}}}

	want := "wms.orders (~2100 rows) — Customer orders.\n" +
		"- id (bigint, PK)\n" +
		"- cust_id (integer, FK -> wms.customers.id) — customer\n" +
		"- status (text) [Values: 'A' ×2000, '" + strings.Repeat("x", 49) + "…' ×100] — " + strings.Repeat("long ", 9) + "long…\n" +
		"- zone (integer) [Values: '0' ×100, '1' ×99, '2' ×98, '3' ×97, '4' ×96, '5' ×95, '6' ×94, '7' ×93, '8' ×92, '9' ×91, '10' ×90, '11' ×89, '12' ×88, '13' ×87, '14' ×86, '15' ×85, '16' ×84, '17' ×83, '18' ×82, '19' ×81, … 2 more]"
	if got := renderTable(info, doc); got != want {
		t.Errorf("renderTable =\n%s\nwant\n%s", got, want)
	}
	if got := renderTable(info, nil); !strings.HasPrefix(got, "wms.orders (~2100 rows) — db comment\n") {
		t.Errorf("no doc: header falls back to comment, got %q", strings.SplitN(got, "\n", 2)[0])
	}

	var cols []store.Column
	for i := range 10 {
		cols = append(cols, store.Column{Name: fmt.Sprint("c", i)})
	}
	tb := store.Table{Info: store.TableInfo{Comment: "db comment", RowEstimate: 7, Columns: cols}, Doc: doc}
	if got, want := summary(tb), "Customer orders.; ~7 rows; columns: c0, c1, c2, c3, c4, c5, c6, c7, ... (+2 more)"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	tb.Doc, tb.Info.Columns = nil, cols[:2]
	if got, want := summary(tb), "db comment; ~7 rows; columns: c0, c1"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

type mapState map[string]any

func (m mapState) Get(k string) (any, error) {
	if v, ok := m[k]; ok {
		return v, nil
	}
	return nil, session.ErrStateKeyNotExist
}
func (m mapState) Set(k string, v any) error { m[k] = v; return nil }
func (m mapState) All() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		for k, v := range m {
			if !yield(k, v) {
				return
			}
		}
	}
}

type cardCtx struct {
	agent.StrictContextMock
	state mapState
}

func (*cardCtx) InvocationID() string        { return "inv1" }
func (*cardCtx) UserContent() *genai.Content { return genai.NewContentFromText("q", genai.RoleUser) }
func (c *cardCtx) State() session.State      { return c.state }

func TestSeedContext(t *testing.T) {
	user := func(s string) *genai.Content { return genai.NewContentFromText(s, genai.RoleUser) }
	seed := func(card string, in []*genai.Content) (*model.LLMRequest, error) {
		c := &cardCtx{agent.NewStrictContextMock(context.Background()), mapState{"temp:card:inv1": card}}
		req := &model.LLMRequest{Contents: in}
		_, err := (&Tools{}).seedContext(c, req)
		return req, err
	}

	first, last := user("first"), user("last")
	in := []*genai.Content{first, genai.NewContentFromText("reply", genai.RoleModel), last}
	req, err := seed("CARD", in)
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Contents[2]; len(got.Parts) != 2 || got.Parts[0].Text != "CARD" || got.Parts[1].Text != "last" {
		t.Errorf("last user message = %+v", got.Parts)
	}
	if req.Contents[0] != first || in[2] != last || len(last.Parts) != 1 {
		t.Error("input contents mutated or other messages replaced")
	}

	for name, card := range map[string]string{"empty card": ""} {
		if req, _ := seed(card, []*genai.Content{user("q")}); len(req.Contents[0].Parts) != 1 {
			t.Errorf("%s: contents changed", name)
		}
	}
	if req, err := seed("CARD", []*genai.Content{genai.NewContentFromText("m", genai.RoleModel)}); err != nil || len(req.Contents[0].Parts) != 1 {
		t.Errorf("no user text: err=%v contents=%+v", err, req.Contents)
	}
}
