package sqlingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"ingestion-adk/internal/store"
)

const (
	maxText   = 50  // longer values and descriptions are cut in rendered schema text
	maxValues = 20  // low-cardinality values listed per column
	maxCell   = 200 // run_sql cells longer than this are cut before the agent sees them

	maxRequestTokens = 150000 // per-request budget, leaves room for output within the 262k window
	// modeled on Anthropic's clear_tool_uses_20250919 context edit: above clearTrigger estimated prompt
	// tokens (system instruction included) all but the newest clearKeep tool outputs are cleared.
	clearTrigger = 30000
	clearKeep    = 5

	cardSearchK  = 20
	cardTables   = 5 // tables from search hits, before one FK hop
	cardExamples = 3
	cardDocs     = 3
	// ponytail: bytes/4 token estimate and a guessed qa_pair distance cut; calibrate both against eval
	// (UsageMetadata prompt tokens, hit distances) if card size or example quality matters.
	cardTokens     = 2500
	maxExampleDist = 0.3
)

// seedContext is the assistant's BeforeModelCallback: it prepends a context card (schema, Q→SQL examples,
// document chunks retrieved for the user's question) to the latest user message of the request. The card
// is built once per invocation and lives only in requests, never in the session or the instruction.
func (t *Tools) seedContext(ctx agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	i := lastUserText(req.Contents)
	if i < 0 {
		return nil, nil
	}
	key := "temp:card:" + ctx.InvocationID()
	v, err := ctx.State().Get(key)
	if errors.Is(err, session.ErrStateKeyNotExist) {
		if v, _, err = t.BuildCard(ctx, contentText(ctx.UserContent())); err == nil {
			err = ctx.State().Set(key, v)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("context card: %w", err)
	}
	card := v.(string)
	if card == "" {
		return nil, nil
	}
	old := req.Contents[i]
	req.Contents = slices.Clone(req.Contents) // contents are shared with session events: replace, never mutate
	req.Contents[i] = &genai.Content{Role: old.Role, Parts: append([]*genai.Part{genai.NewPartFromText(card)}, old.Parts...)}
	return nil, nil
}

// BuildCard runs one knowledge search for q and renders the card: the hit tables (plus their FK targets)
// as compact schema, close approved Q→SQL pairs, and document chunks. dropped is how many collected
// tables the token budget cut (exported for cmd/eval calibration).
func (t *Tools) BuildCard(ctx context.Context, q string) (card string, dropped int, err error) {
	if strings.TrimSpace(q) == "" {
		return "", 0, nil
	}
	hits, err := t.Store.Search(ctx, store.QueryPrefix+q, store.Kinds, cardSearchK)
	if err != nil {
		return "", 0, err
	}
	all, err := t.Store.Tables(ctx)
	if err != nil {
		return "", 0, err
	}
	byName := map[string]store.Table{}
	for _, tb := range all {
		if tb.Included {
			byName[tb.Name] = tb
		}
	}
	var names, examples, docs []string
	addTable := func(n string) {
		if _, ok := byName[n]; ok && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, h := range hits {
		switch h.Kind {
		case "qa_pair":
			if len(examples) < cardExamples && h.Distance < maxExampleDist {
				sql, _ := h.Metadata["sql"].(string)
				examples = append(examples, "Q: "+h.Content+"\nSQL: "+sql)
				tables, _ := h.Metadata["tables"].([]any)
				for _, tb := range tables {
					n, _ := tb.(string)
					addTable(n)
				}
			}
		case "doc_chunk":
			if len(docs) < cardDocs {
				heading, _ := h.Metadata["heading"].(string)
				docs = append(docs, fmt.Sprintf("[%s — %s]\n%s", h.Source, heading, h.Content))
			}
		default: // table, column, value
			if n, _ := h.Metadata["table"].(string); len(names) < cardTables {
				addTable(n)
			}
		}
	}
	for _, n := range names { // one FK hop; range copies the slice header, so added tables are not expanded
		for _, fk := range byName[n].Info.ForeignKeys {
			addTable(fk.RefTable)
		}
	}
	schema := make([]string, len(names))
	for i, n := range names {
		schema[i] = renderTable(byName[n].Info, byName[n].Doc)
	}
	card = assembleCard(schema, examples, docs)
	for _, s := range schema {
		if !strings.Contains(card, s) {
			dropped++
		}
	}
	return card, dropped, nil
}

// assembleCard joins the card sections, dropping the lowest-ranked tables until it fits cardTokens.
// Examples and documents are never dropped. Empty sections are left out; no content gives "".
func assembleCard(tables, examples, docs []string) string {
	for {
		body := section("schema", tables) + section("examples", examples) + section("documents", docs)
		if body == "" {
			return ""
		}
		if card := "<context>\n" + body + "</context>"; len(card)/4 <= cardTokens || len(tables) == 0 {
			return card
		}
		tables = tables[:len(tables)-1]
	}
}

func section(tag string, items []string) string {
	if len(items) == 0 {
		return ""
	}
	return "<" + tag + ">\n" + strings.Join(items, "\n\n") + "\n</" + tag + ">\n"
}

// pruneRequest is the assistant's BeforeModelCallback for multi-turn chats: tool output from earlier turns
// is replaced by a stub in the request (calls, with their SQL, and the answers stay).
func pruneRequest(_ agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	req.Contents = pruneHistory(req.Contents)
	return nil, nil
}

// pruneHistory returns contents with every function response before the latest user message replaced by
// a stub that keeps the call ID and name (Chat Completions needs each tool call answered). The input and
// its contents are not modified.
func pruneHistory(contents []*genai.Content) []*genai.Content {
	last := lastUserText(contents)
	if last <= 0 {
		return contents
	}
	out := slices.Clone(contents)
	for i, c := range out[:last] {
		parts := slices.Clone(c.Parts)
		changed := false
		for j, p := range parts {
			if r := p.FunctionResponse; r != nil {
				parts[j] = stub(r)
				changed = true
			}
		}
		if changed {
			out[i] = &genai.Content{Role: c.Role, Parts: parts}
		}
	}
	return out
}

// clearExclude lists tools whose output is never cleared: the assistant needs the schema text to write SQL.
var clearExclude = []string{"describe_table"}

// stub is the placeholder for an omitted tool output; it keeps the call ID and name.
func stub(r *genai.FunctionResponse) *genai.Part {
	return &genai.Part{FunctionResponse: &genai.FunctionResponse{ID: r.ID, Name: r.Name,
		Response: map[string]any{"pruned": "earlier tool output omitted"}}}
}

// budgetRequest is a BeforeModelCallback that keeps one request small. First clearToolUses drops older
// tool outputs once the estimate passes clearTrigger; then, if the estimate still exceeds
// maxRequestTokens, budgetHistory stubs the oldest remaining outputs until it fits.
func budgetRequest(_ agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	sys := 0
	if req.Config != nil && req.Config.SystemInstruction != nil {
		b, err := json.Marshal(req.Config.SystemInstruction)
		if err != nil {
			return nil, err
		}
		sys = len(b) / 4
	}
	out, err := clearToolUses(req.Contents, clearTrigger-sys, clearKeep, clearExclude)
	if err != nil {
		return nil, err
	}
	out, err = budgetHistory(out, maxRequestTokens-sys)
	if err != nil {
		return nil, err
	}
	req.Contents = out
	return nil, nil
}

// clearToolUses mirrors Anthropic's clear_tool_uses_20250919 context edit (trigger, keep, exclude_tools,
// clear_tool_inputs=false): when the estimate exceeds trigger, every function response older than the
// newest keep ones is replaced with a stub; calls stay visible. Responses from tools in exclude and
// already-stubbed ones are left alone and do not count toward keep. The input and its contents are not
// modified.
func clearToolUses(contents []*genai.Content, trigger, keep int, exclude []string) ([]*genai.Content, error) {
	// ponytail: bytes/4 token estimate, same as budgetHistory.
	b, err := json.Marshal(contents)
	if err != nil {
		return nil, err
	}
	if len(b)/4 <= trigger {
		return contents, nil
	}
	out := slices.Clone(contents)
	seen := 0
	for i, c := range slices.Backward(out) {
		if c == nil {
			continue
		}
		parts := slices.Clone(c.Parts)
		changed := false
		for j, p := range slices.Backward(parts) {
			r := p.FunctionResponse
			if r == nil || r.Response["pruned"] != nil || slices.Contains(exclude, r.Name) {
				continue
			}
			if seen++; seen > keep {
				parts[j] = stub(r)
				changed = true
			}
		}
		if changed {
			out[i] = &genai.Content{Role: c.Role, Parts: parts}
		}
	}
	return out, nil
}

// budgetHistory returns contents under maxTokens, replacing the oldest function responses with a stub
// (ID and name kept) until they fit; it errors if nothing is left to stub. The input and its contents are
// not modified.
func budgetHistory(contents []*genai.Content, maxTokens int) ([]*genai.Content, error) {
	out := slices.Clone(contents)
	for i := range out {
		// ponytail: bytes/4 token estimate; calibrate with UsageMetadata prompt tokens if pruning fires early or late.
		b, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		if len(b)/4 <= maxTokens {
			return out, nil
		}
		c := out[i]
		if c == nil {
			continue
		}
		parts := slices.Clone(c.Parts)
		changed := false
		for j, p := range parts {
			if r := p.FunctionResponse; r != nil && r.Response["pruned"] == nil {
				parts[j] = stub(r)
				changed = true
			}
		}
		if changed {
			out[i] = &genai.Content{Role: c.Role, Parts: parts}
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	if len(b)/4 > maxTokens {
		return nil, fmt.Errorf("request is ~%d tokens, over the %d budget, with no tool output left to prune", len(b)/4, maxTokens)
	}
	return out, nil
}

// lastUserText returns the index of the latest user-role content with text (tool responses are user-role
// but carry no text), or -1.
func lastUserText(contents []*genai.Content) int {
	for i, c := range slices.Backward(contents) {
		if c != nil && c.Role == genai.RoleUser && contentText(c) != "" {
			return i
		}
	}
	return -1
}

func contentText(c *genai.Content) string {
	if c == nil {
		return ""
	}
	var b strings.Builder
	for _, p := range c.Parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// renderTable is the compact schema text the chat assistant reads: one header line, one line per column
// with type, keys, coded values (with row counts, so a constant or near-constant column shows as such) and
// description. No samples, defaults or nullability.
func renderTable(info store.TableInfo, doc *store.TableDoc) string {
	desc := info.Comment
	colDesc := map[string]string{}
	if doc != nil {
		if doc.Description != "" {
			desc = doc.Description
		}
		for _, c := range doc.Columns {
			colDesc[c.Name] = c.Description
		}
	}
	fk := map[string]string{}
	for _, k := range info.ForeignKeys {
		for i, c := range k.Columns {
			fk[c] = k.RefTable + "." + k.RefColumns[i]
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s (~%d rows)", info.Name(), info.RowEstimate)
	if desc != "" {
		b.WriteString(" — " + trunc(desc))
	}
	for _, c := range info.Columns {
		fmt.Fprintf(&b, "\n- %s (%s", c.Name, c.Type)
		if slices.Contains(info.PrimaryKey, c.Name) {
			b.WriteString(", PK")
		}
		if ref, ok := fk[c.Name]; ok {
			b.WriteString(", FK -> " + ref)
		}
		b.WriteString(")")
		if len(c.Values) > 0 {
			var vals []string
			for _, v := range c.Values[:min(len(c.Values), maxValues)] {
				vals = append(vals, fmt.Sprintf("'%s' ×%d", trunc(v.Value), v.Count))
			}
			if n := len(c.Values) - len(vals); n > 0 {
				vals = append(vals, fmt.Sprintf("… %d more", n))
			}
			b.WriteString(" [Values: " + strings.Join(vals, ", ") + "]")
		}
		d := colDesc[c.Name]
		if d == "" {
			d = c.Comment
		}
		if d != "" {
			b.WriteString(" — " + trunc(d))
		}
	}
	return b.String()
}

// tableContext is the table text describe_table returns and pipeline prompts embed: renderTable, the
// introspected sample rows (pipe-separated, NULL for null) and the table's glossary entries.
func tableContext(ctx context.Context, st *store.Store, info store.TableInfo, doc *store.TableDoc) (string, error) {
	gl, err := st.Glossary(ctx, info.Name())
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(renderTable(info, doc))
	if s := info.Samples; len(s.Rows) > 0 {
		b.WriteString("\nSample rows (" + strings.Join(s.Columns, " | ") + "):")
		for _, r := range s.Rows {
			cells := make([]string, len(r))
			for i, v := range r {
				cells[i] = "NULL"
				if v != nil {
					cells[i] = trunc(*v)
				}
			}
			b.WriteString("\n" + strings.Join(cells, " | "))
		}
	}
	if len(gl) > 0 {
		b.WriteString("\nGlossary (human answers, facts):")
		for _, e := range gl {
			fmt.Fprintf(&b, "\n- %s: %s -> %s", e.Scope, e.Term, e.Meaning)
		}
	}
	return b.String(), nil
}

// trunc cuts s to maxText runes, marking the cut with "…".
func trunc(s string) string { return truncTo(s, maxText) }

// truncTo collapses whitespace in s and cuts it to n runes, marking the cut with "…".
func truncTo(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
