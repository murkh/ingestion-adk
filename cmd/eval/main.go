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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/telemetry"
	"google.golang.org/genai"

	"ingestion-adk/internal/sqlingest"
	"ingestion-adk/internal/store"
)

type result struct {
	ID             string   `json:"id"`
	Turn           int      `json:"turn"`
	Tags           []string `json:"tags"`
	Question       string   `json:"question"`
	PromptTok      int32    `json:"prompt_tok"`
	OutTok         int32    `json:"out_tok"`
	ModelCalls     int      `json:"model_calls"`
	Tools          []string `json:"tools"`
	SQLErrors      int      `json:"sql_errors"`
	SQL            string   `json:"sql"`
	SQLSource      string   `json:"sql_source"` // "answer" (shown in the final answer) or "run_sql" (last successful call)
	Pass           *bool    `json:"pass"`       // nil = not scored; true = F1 1
	Near           bool     `json:"near"`       // not a pass, but no key column missing and col_f1 >= 0.9
	Diff           []string `json:"diff,omitempty"` // NEAR only: up to 5 gold-only (-) and 5 pred-only (+) key tuples
	EX             bool     `json:"ex"`         // exact match on every gold column
	F1             float64  `json:"f1"`
	Precision      float64  `json:"precision"`
	Recall         float64  `json:"recall"`
	ColF1          float64  `json:"col_f1"`
	PredRows       int      `json:"pred_rows"`
	GoldRows       int      `json:"gold_rows"`
	GoldUsed       *int     `json:"gold_used,omitempty"` // with alt_sql: 0 = expected_sql, n = alt_sql[n-1], whichever scored best
	Ambiguous      bool     `json:"ambiguous"`
	AgentError     string   `json:"agent_error,omitempty"` // the agent run failed (model/tool-call error), not wrong SQL
	Reason         string   `json:"reason,omitempty"`
	Platform       *bool    `json:"platform,omitempty"` // -platform-ruler verdict; nil = not graded
	PlatformReason string   `json:"platform_reason,omitempty"`
	Secs           float64  `json:"secs"`
	Answer         string   `json:"answer"`
}

// unpinned matches SQL that reads the clock: golds must pin their dates (an explicit LIMIT is allowed, see the yaml ROW-CAP RULE).
var unpinned = regexp.MustCompile(`(?i)\b(current_date|current_time|current_timestamp|localtime|localtimestamp)\b|\b(now|clock_timestamp|statement_timestamp|transaction_timestamp)\s*\(|'(now|today|yesterday|tomorrow)'`)

func main() {
	questions := flag.String("q", "wms3pl-corrected/*.yaml","questions file glob (.jsonl or .yaml)")
	label := flag.String("label", "run", "name of this run (output file prefix)")
	only := flag.String("only", "", "run only the case with this id")
	check := flag.Bool("check", false, "only validate expected SQL (runs, key columns, rows > 0 and in range); no agent")
	rescore := flag.String("rescore", "", "re-score an earlier run's .jsonl against the current expected SQL; no agent")
	shortcut := flag.Bool("shortcut", false, "no agent: calibrate context card size and grade the top qa_pair's SQL as a golden shortcut")
	// assumed openai.gpt-oss-120b Bedrock pricing ($ per M tokens), verify
	priceIn := flag.Float64("price-in", 0.15, "input price, $ per M tokens")
	priceOut := flag.Float64("price-out", 0.60, "output price, $ per M tokens")
	jobs := flag.Int("j", 4, "cases run concurrently (1 = sequential; use 1 when measuring latency)")
	platformRuler := flag.Bool("platform-ruler", false, "also grade with the platform exec-match ruler (eval/compare.py): expected_sql or any alt_sql, 10-sig-fig numbers, midnight timestamp = date")
	mergeFlag := flag.String("merge", "", "comma-separated .jsonl runs: per-case pass counts, pass@all/any/majority and flip list; no agent")
	flag.Parse()
	ctx := context.Background()
	log.SetFlags(0)
	if *mergeFlag != "" {
		mergeReport(strings.Split(*mergeFlag, ","))
		return
	}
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
	bad := 0                        // -check: golds with 0 rows or outside expected_row_count_range
	want := map[string]store.Rows{} // expected_sql → rows; every expected query must run (fail fast)
	for _, c := range cases {
		for _, t := range c.turns() {
			if t.ExpectedSQL == "" {
				continue
			}
			if want[t.ExpectedSQL], err = tools.Query(ctx, t.ExpectedSQL); err != nil {
				log.Fatalf("%s: expected_sql: %v", c.ID, err)
			}
			if _, err := keyIdx(want[t.ExpectedSQL], t.KeyColumns); err != nil {
				log.Fatalf("%s: %v", c.ID, err)
			}
			for _, alt := range t.AltSQL {
				if want[alt], err = tools.Query(ctx, alt); err != nil {
					log.Fatalf("%s: alt_sql: %v", c.ID, err)
				}
				if _, err := keyIdx(want[alt], t.KeyColumns); err != nil {
					log.Fatalf("%s: alt_sql: %v", c.ID, err)
				}
			}
			if *check {
				n := len(want[t.ExpectedSQL].Rows)
				var bads []string
				if err := checkRows(n, t.RowRange); err != nil {
					bads = append(bads, err.Error())
				}
				for _, q := range append([]string{t.ExpectedSQL}, t.AltSQL...) {
					if unpinned.MatchString(q) {
						bads = append(bads, "unpinned date: "+unpinned.FindString(q))
					}
				}
				for i, alt := range t.AltSQL {
					if err := checkRows(len(want[alt].Rows), t.RowRange); err != nil {
						bads = append(bads, fmt.Sprintf("alt_sql %d: %v", i+1, err))
					}
					if score(want[alt], want[t.ExpectedSQL], t.KeyColumns).F1 == 1 {
						bads = append(bads, fmt.Sprintf("alt_sql %d duplicates expected_sql", i+1))
					}
				}
				if len(bads) > 0 {
					bad++
					fmt.Printf("%-24s rows=%d BAD %s\n", c.ID, n, strings.Join(bads, "; "))
				} else {
					fmt.Printf("%-24s rows=%d ok\n", c.ID, n)
				}
			}
		}
	}
	if *check {
		fmt.Printf("\n%d cases, %d bad\n", len(cases), bad)
		if bad > 0 {
			os.Exit(1)
		}
		return
	}

	if *shortcut {
		shortcutReport(ctx, tools, st, cases, want)
		return
	}

	// Exports ADK spans (model + tool calls) when OTEL_EXPORTER_OTLP_*ENDPOINT is set, e.g. to Langfuse.
	tel, err := telemetry.New(ctx)
	if err != nil {
		log.Fatal(err)
	}
	tel.SetGlobalOtelProviders()
	defer func() {
		if err := tel.Shutdown(ctx); err != nil {
			log.Fatal(err)
		}
	}()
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

	prior, err := loadResults(*rescore)
	if err != nil {
		log.Fatal(err)
	}
	// Cases run concurrently (one session each); turns within a case stay sequential.
	perCase := make([][]result, len(cases))
	sem := make(chan struct{}, max(*jobs, 1))
	var wg sync.WaitGroup
	var mu sync.Mutex // serializes progress lines
	for k, c := range cases {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			perCase[k] = runCase(ctx, r, tools, want, prior, *rescore != "", c, *platformRuler)
			mu.Lock()
			defer mu.Unlock()
			for _, res := range perCase[k] {
				why := res.Reason
				if res.AgentError != "" {
					why = addReason("agent: "+res.AgentError, why)
				}
				plat := ""
				if res.Platform != nil {
					plat = " plat=PASS"
					if !*res.Platform {
						plat = " plat=FAIL " + res.PlatformReason
					}
				}
				fmt.Printf("%-24s t%d %-5s f1=%.2f col_f1=%.2f rows=%d/%d tok=%-6d model=%d tools=%v %.1fs %s%s\n", res.ID, res.Turn,
					verdict(res), res.F1, res.ColF1, res.PredRows, res.GoldRows, res.PromptTok+res.OutTok, res.ModelCalls, res.Tools,
					res.Secs, why, plat)
			}
		})
	}
	wg.Wait()
	var results []result // case order, so the output file and summary are deterministic
	for _, rs := range perCase {
		for _, res := range rs {
			if err := enc.Encode(res); err != nil {
				log.Fatal(err)
			}
			results = append(results, res)
		}
	}
	summarize(results, *priceIn, *priceOut)
	fmt.Println("→", outPath)
}

// runCase runs (or, with rescore, reloads from prior) each turn of c in order and scores it against want.
func runCase(ctx context.Context, r *runner.Runner, tools *sqlingest.Tools, want map[string]store.Rows,
	prior map[string]result, rescore bool, c evalCase, platformRuler bool) []result {
	var out []result
	for i, t := range c.turns() {
		var res result
		if !rescore {
			res = runTurn(ctx, r, c.ID, t.Question)
		} else if p, ok := prior[fmt.Sprintf("%s/%d", c.ID, i+1)]; ok {
			// Same agent output, scored against the current expected SQL.
			res = result{Question: p.Question, PromptTok: p.PromptTok, OutTok: p.OutTok,
				ModelCalls: p.ModelCalls, Tools: p.Tools, SQLErrors: p.SQLErrors, SQL: p.SQL, SQLSource: p.SQLSource,
				AgentError: p.AgentError, Secs: p.Secs, Answer: p.Answer}
		} else {
			continue
		}
		res.ID, res.Turn, res.Tags = c.ID, i+1, c.Tags
		if t.ExpectedSQL != "" {
			golds := []store.Rows{want[t.ExpectedSQL]}
			for _, alt := range t.AltSQL {
				golds = append(golds, want[alt])
			}
			res.Ambiguous = t.Ambiguous
			res.GoldRows = len(golds[0].Rows)
			switch got, err := tools.Query(ctx, res.SQL); {
			case res.SQL == "":
				res.Reason = addReason(res.Reason, "no successful run_sql")
			case err != nil:
				res.Reason = addReason(res.Reason, "rerun: "+err.Error())
			default:
				s, used := bestScore(got, golds, t.KeyColumns)
				if len(golds) > 1 {
					res.GoldUsed = &used
				}
				res.GoldRows = len(golds[used].Rows)
				res.PredRows, res.EX, res.ColF1 = len(got.Rows), s.EX, s.ColF1
				res.Near = s.F1 < 1 && s.ColF1 >= 0.9 && len(s.Missing) == 0
				if res.Near {
					res.Diff = diffRows(got, golds[used], s.pi, s.gi)
				}
				res.F1, res.Precision, res.Recall = s.F1, s.Precision, s.Recall
				if s.F1 < 1 {
					res.Reason = addReason(res.Reason, s.reason(res.PredRows, res.GoldRows))
				}
				if platformRuler {
					m, why := platformMatch(got, golds[0], t.KeyColumns) // a miss reports expected_sql's reason
					for _, g := range golds[1:] {
						if ok, w := platformMatch(got, g, t.KeyColumns); ok && !m {
							m, why = true, w
						}
					}
					res.Platform, res.PlatformReason = &m, why
				}
			}
			if platformRuler && res.Platform == nil {
				res.Platform = new(bool)
			}
			pass := res.F1 == 1
			res.Pass = &pass
		}
		out = append(out, res)
	}
	return out
}

var answerSQL = regexp.MustCompile("(?is)```sql\\s*\\n(.*?)```")

// runTurn sends one user message in the case's session (one session per case) and collects usage from the events.
func runTurn(ctx context.Context, r *runner.Runner, sessionID, q string) result {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	// One root span per turn: one Langfuse trace named by case id, turns of a case grouped as a session.
	ctx, span := otel.Tracer("eval").Start(ctx, sessionID, trace.WithAttributes(
		attribute.String("langfuse.trace.name", sessionID),
		attribute.String("langfuse.session.id", sessionID),
		attribute.StringSlice("langfuse.trace.tags", []string{"eval"}),
		attribute.String("langfuse.trace.input", q),
	))
	defer span.End()
	res := result{Question: q, Tools: []string{}}
	sqlByCall := map[string]string{}
	final := false
	start := time.Now()
	for ev, err := range r.Run(ctx, "eval", sessionID, genai.NewContentFromText(q, genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			res.AgentError = err.Error()
			break
		}
		if u := ev.UsageMetadata; u != nil {
			res.ModelCalls++
			res.PromptTok += u.PromptTokenCount
			res.OutTok += u.CandidatesTokenCount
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
			// Only the agent's final response is the answer; text beside tool calls is intermediate.
			case p.Text != "" && !p.Thought && ev.Content.Role == genai.RoleModel && ev.IsFinalResponse():
				res.Answer, final = p.Text, true
			}
		}
	}
	if !final && res.AgentError == "" {
		res.AgentError = "no final response"
	}
	// The scored SQL is the one the final answer presents (first ```sql block), so helper queries run after
	// it (e.g. a COUNT for a truncated preview) don't replace it; else the last successful run_sql.
	res.SQLSource = "run_sql"
	if m := answerSQL.FindStringSubmatch(res.Answer); m != nil {
		res.SQL, res.SQLSource = strings.TrimSpace(m[1]), "answer"
	}
	res.Secs = time.Since(start).Seconds()
	span.SetAttributes(attribute.String("langfuse.trace.output", res.Answer))
	if res.AgentError != "" {
		span.SetStatus(codes.Error, res.AgentError)
	}
	return res
}

// checkRows rejects an empty gold (any empty answer would match it) and one outside its [min, max] range.
func checkRows(n int, rng []int) error {
	switch {
	case n == 0:
		return errors.New("0 rows")
	case len(rng) == 2 && (n < rng[0] || n > rng[1]):
		return fmt.Errorf("outside expected_row_count_range %v", rng)
	}
	return nil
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
