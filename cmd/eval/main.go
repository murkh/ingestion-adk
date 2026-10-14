// Command eval runs the chat assistant over eval/questions.jsonl and reports tokens, tool calls,
// model calls, latency and result accuracy (the last successful run_sql vs expected_sql).
//
//	go run ./cmd/eval -label baseline
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"ingestion-adk/internal/sqlingest"
	"ingestion-adk/internal/store"
)

type turn struct {
	Question    string `json:"question"`
	ExpectedSQL string `json:"expected_sql"` // empty = not scored (document questions)
}

type evalCase struct {
	ID          string   `json:"id"`
	Question    string   `json:"question"`
	ExpectedSQL string   `json:"expected_sql"`
	Turns       []turn   `json:"turns"` // multi-turn conversation; overrides Question/ExpectedSQL
	Tags        []string `json:"tags"`
}

func (c evalCase) turns() []turn {
	if len(c.Turns) > 0 {
		return c.Turns
	}
	return []turn{{c.Question, c.ExpectedSQL}}
}

type result struct {
	ID         string   `json:"id"`
	Turn       int      `json:"turn"`
	Tags       []string `json:"tags"`
	Question   string   `json:"question"`
	PromptTok  int32    `json:"prompt_tok"`
	OutTok     int32    `json:"out_tok"`
	CachedTok  int32    `json:"cached_tok"`
	ModelCalls int      `json:"model_calls"`
	Tools      []string `json:"tools"`
	SQLErrors  int      `json:"sql_errors"`
	SQL        string   `json:"sql"`
	Pass       *bool    `json:"pass"` // nil = not scored
	Reason     string   `json:"reason,omitempty"`
	Secs       float64  `json:"secs"`
	Answer     string   `json:"answer"`
}

func main() {
	questions := flag.String("q", "eval/questions.jsonl", "questions file")
	label := flag.String("label", "run", "name of this run (output file prefix)")
	only := flag.String("only", "", "run only the case with this id")
	flag.Parse()
	ctx := context.Background()
	log.SetFlags(0)
	if err := loadDotEnv(".env"); err != nil {
		log.Fatal(err)
	}

	st, err := store.Open(ctx, mustEnv("VECTOR_DATABASE_URL"),
		store.NewEmbedder(mustEnv("EMBED_BASE_URL"), mustEnv("EMBED_API_KEY"), mustEnv("EMBED_MODEL")))
	if err != nil {
		log.Fatal(err)
	}
	defer st.Pool.Close()
	llm, err := openaimodel.NewModel(ctx, mustEnv("LLM_MODEL"), &openaimodel.ClientConfig{
		APIKey:  mustEnv("LLM_API_KEY"),
		BaseURL: mustEnv("LLM_BASE_URL"),
		API:     openaimodel.APIChatCompletions,
	})
	if err != nil {
		log.Fatal(err)
	}
	src, err := pgxpool.New(ctx, mustEnv("SOURCE_DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()
	tools := &sqlingest.Tools{Src: src, Store: st}
	assistant, err := sqlingest.NewAssistant(llm, tools)
	if err != nil {
		log.Fatal(err)
	}

	cases, err := loadCases(*questions, *only)
	if err != nil {
		log.Fatal(err)
	}
	want := map[string]store.Rows{} // expected_sql → rows; every expected query must run (fail fast)
	for _, c := range cases {
		for _, t := range c.turns() {
			if t.ExpectedSQL == "" {
				continue
			}
			if want[t.ExpectedSQL], err = tools.Query(ctx, t.ExpectedSQL); err != nil {
				log.Fatalf("%s: expected_sql: %v", c.ID, err)
			}
		}
	}

	r, err := runner.New(runner.Config{AppName: "eval", Agent: assistant, SessionService: session.InMemoryService(), AutoCreateSession: true})
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll("eval-out", 0o755); err != nil {
		log.Fatal(err)
	}
	outPath := filepath.Join("eval-out", *label+"-"+time.Now().Format("20060102-150405")+".jsonl")
	out, err := os.Create(outPath)
	if err != nil {
		log.Fatal(err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)

	var results []result
	for _, c := range cases {
		for i, t := range c.turns() {
			res := runTurn(ctx, r, c.ID, t.Question)
			res.ID, res.Turn, res.Tags = c.ID, i+1, c.Tags
			if t.ExpectedSQL != "" {
				pass := false
				switch got, err := tools.Query(ctx, res.SQL); {
				case res.SQL == "":
					res.Reason = addReason(res.Reason, "no successful run_sql")
				case err != nil:
					res.Reason = addReason(res.Reason, "rerun: "+err.Error())
				case !sameRows(got, want[t.ExpectedSQL]):
					res.Reason = addReason(res.Reason, "rows differ")
				default:
					pass = true
				}
				res.Pass = &pass
			}
			if err := enc.Encode(res); err != nil {
				log.Fatal(err)
			}
			results = append(results, res)
			fmt.Printf("%-24s t%d %-5s tok=%-6d model=%d tools=%v %.1fs %s\n", c.ID, res.Turn, verdict(res.Pass),
				res.PromptTok+res.OutTok, res.ModelCalls, res.Tools, res.Secs, res.Reason)
		}
	}
	summarize(results)
	fmt.Println("→", outPath)
}

// runTurn sends one user message in the case's session (one session per case) and collects usage from the events.
func runTurn(ctx context.Context, r *runner.Runner, sessionID, q string) result {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	res := result{Question: q, Tools: []string{}}
	sqlByCall := map[string]string{}
	start := time.Now()
	for ev, err := range r.Run(ctx, "eval", sessionID, genai.NewContentFromText(q, genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			res.Reason = "agent: " + err.Error()
			break
		}
		if u := ev.UsageMetadata; u != nil {
			res.ModelCalls++
			res.PromptTok += u.PromptTokenCount
			res.OutTok += u.CandidatesTokenCount
			res.CachedTok += u.CachedContentTokenCount
		}
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			switch {
			case p.FunctionCall != nil:
				res.Tools = append(res.Tools, p.FunctionCall.Name)
				if p.FunctionCall.Name == "run_sql" {
					sqlByCall[p.FunctionCall.ID], _ = p.FunctionCall.Args["sql"].(string)
				}
			case p.FunctionResponse != nil && p.FunctionResponse.Name == "run_sql":
				if _, failed := p.FunctionResponse.Response["error"]; failed {
					res.SQLErrors++
				} else {
					res.SQL = sqlByCall[p.FunctionResponse.ID]
				}
			case p.Text != "" && !p.Thought && ev.Content.Role == genai.RoleModel:
				res.Answer = p.Text
			}
		}
	}
	res.Secs = time.Since(start).Seconds()
	return res
}

// sameRows reports whether pred answers gold: equal row counts, and every gold column's values (as a
// multiset, numbers rounded to 2 decimals) equal some pred column's. Extra or reordered pred columns pass.
// ponytail: columns are compared independently (row pairing ignored); tighten if false passes show up.
func sameRows(pred, gold store.Rows) bool {
	if len(pred.Rows) != len(gold.Rows) || pred.Truncated != gold.Truncated {
		return false
	}
	predCols := make([]string, len(pred.Columns))
	for i := range pred.Columns {
		predCols[i] = column(pred, i)
	}
	for i := range gold.Columns {
		if !slices.Contains(predCols, column(gold, i)) {
			return false
		}
	}
	return true
}

// column returns column i's normalized values, sorted and joined.
func column(r store.Rows, i int) string {
	vals := make([]string, len(r.Rows))
	for j, row := range r.Rows {
		switch v := row[i]; {
		case v == nil:
			vals[j] = "\x00NULL"
		default:
			vals[j] = *v
			if f, err := strconv.ParseFloat(*v, 64); err == nil {
				vals[j] = strconv.FormatFloat(f, 'f', 2, 64)
			}
		}
	}
	slices.Sort(vals)
	return strings.Join(vals, "\x1f")
}

func loadCases(path, only string) ([]evalCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cases []evalCase
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var c evalCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		if only == "" || c.ID == only {
			cases = append(cases, c)
		}
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no cases in %s (only=%q)", path, only)
	}
	return cases, sc.Err()
}

func summarize(rs []result) {
	var tok, tools, models, secs []float64
	var cached int32
	fired := map[string]int{}
	pass, scored := map[string]int{}, map[string]int{}
	for _, r := range rs {
		tok = append(tok, float64(r.PromptTok+r.OutTok))
		tools = append(tools, float64(len(r.Tools)))
		models = append(models, float64(r.ModelCalls))
		secs = append(secs, r.Secs)
		cached += r.CachedTok
		seen := map[string]bool{}
		for _, t := range r.Tools {
			if !seen[t] {
				seen[t] = true
				fired[t]++
			}
		}
		if r.Pass == nil {
			continue
		}
		for _, tag := range append([]string{"all"}, r.Tags...) {
			scored[tag]++
			if *r.Pass {
				pass[tag]++
			}
		}
	}
	fmt.Printf("\nturns=%d  median: tokens=%.0f tool_calls=%.0f model_calls=%.0f latency=%.1fs  cached_tokens=%d\n",
		len(rs), median(tok), median(tools), median(models), median(secs), cached)
	for _, tag := range slices.Sorted(maps.Keys(scored)) {
		fmt.Printf("pass %-12s %d/%d (%.0f%%)\n", tag, pass[tag], scored[tag], 100*float64(pass[tag])/float64(scored[tag]))
	}
	for _, t := range slices.Sorted(maps.Keys(fired)) {
		fmt.Printf("fires %-16s %.0f%% of turns\n", t, 100*float64(fired[t])/float64(len(rs)))
	}
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	slices.Sort(xs)
	if n := len(xs); n%2 == 0 {
		return (xs[n/2-1] + xs[n/2]) / 2
	}
	return xs[len(xs)/2]
}

func verdict(p *bool) string {
	switch {
	case p == nil:
		return "-"
	case *p:
		return "PASS"
	}
	return "FAIL"
}

// addReason keeps an earlier reason (e.g. an agent error) ahead of the scoring reason.
func addReason(prev, reason string) string {
	if prev != "" {
		return prev + "; " + reason
	}
	return reason
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("missing required env var %s (see .env.example)", k)
	}
	return v
}

// loadDotEnv sets KEY=VALUE lines from path without overriding variables already set (same as cmd/server).
func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, ok := strings.Cut(line, "=")
		if line == "" || strings.HasPrefix(line, "#") || !ok {
			continue
		}
		if _, set := os.LookupEnv(strings.TrimSpace(k)); !set {
			os.Setenv(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
	return sc.Err()
}
