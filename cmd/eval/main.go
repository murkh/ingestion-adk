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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-yaml"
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

type turn struct {
	Question    string   `json:"question"`
	ExpectedSQL string   `json:"expected_sql"` // empty = not scored (document questions)
	KeyColumns  []string `json:"key_columns"`  // gold columns scored; empty = all
	RowRange    []int    `json:"-"`            // yaml expected_row_count_range [min, max]; checked by -check
	AltSQL      []string `json:"-"`            // yaml alt_sql: other accepted answers; the best-scoring of these and ExpectedSQL counts
	Ambiguous   bool     `json:"-"`            // yaml ambiguous: more than one reading of the question (recorded only)
}

// yamlFile is the wms3pl/*.yaml query format (evidence, notes and row-count ranges are not used).
type yamlFile struct {
	Queries []struct {
		ID             string   `yaml:"id"`
		Tier           string   `yaml:"tier"`
		Question       string   `yaml:"question"`
		GroundTruthSQL string   `yaml:"ground_truth_sql"`
		KeyColumns     []string `yaml:"key_columns"`
		RowRange       []int    `yaml:"expected_row_count_range"`
		AltSQL         []string `yaml:"alt_sql"`
		Ambiguous      bool     `yaml:"ambiguous"`
	} `yaml:"queries"`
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
	return []turn{{c.Question, c.ExpectedSQL, nil, nil, nil, false}}
}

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

type scores struct {
	F1, Precision, Recall float64  // row-level, on gold's key columns
	ColF1                 float64  // mean per-key-column value F1: partial credit when rows or a column are off
	EX                    bool     // exact match on every gold column
	Missing               []string // key columns with no pred column sharing any value
	gi, pi                []int    // gold and matched pred columns the row F1 compared (implied constants skipped)
}

// bestScore scores pred against each gold (the expected SQL first, then its alt_sql results) and returns the
// highest F1 with its index; a tie keeps the earlier gold.
func bestScore(pred store.Rows, golds []store.Rows, keys []string) (best scores, used int) {
	for i, g := range golds {
		if s := score(pred, g, keys); i == 0 || s.F1 > best.F1 {
			best, used = s, i
		}
	}
	return best, used
}

// score compares pred to gold. Rows are multisets of normalized tuples (numbers rounded to 2 decimals).
// Each gold column is matched to a pred column by name, else by identical values, else by most shared
// values, so renamed, reordered or extra pred columns don't cost anything.
func score(pred, gold store.Rows, keys []string) scores {
	if len(pred.Rows) == 0 && len(gold.Rows) == 0 {
		return scores{F1: 1, Precision: 1, Recall: 1, ColF1: 1, EX: true}
	}
	if len(pred.Rows) == 0 || len(gold.Rows) == 0 || len(pred.Columns) == 0 {
		return scores{}
	}
	var s scores
	keyCols, _ := keyIdx(gold, keys) // checked when gold was loaded
	var gi, pi []int
	var colF1 []float64
	for _, g := range keyCols {
		p := matchColumn(pred, gold, g)
		goldVals := column(gold, g)
		f := multisetF1(column(pred, p), goldVals)
		if shared(column(pred, p), goldVals) == 0 {
			if len(goldVals) > 1 && goldVals[0] == goldVals[len(goldVals)-1] && !strings.EqualFold(pred.Columns[p], gold.Columns[g]) {
				continue // one value in every gold row (e.g. the flag filtered on): implied, not required
			}
			s.Missing = append(s.Missing, gold.Columns[g])
		}
		gi, pi, colF1 = append(gi, g), append(pi, p), append(colF1, f)
	}
	for _, f := range colF1 {
		s.ColF1 += f / float64(len(colF1))
	}
	if len(colF1) == 0 {
		s.ColF1 = 1
	}
	s.gi, s.pi = gi, pi
	s.F1, s.Precision, s.Recall = rowF1(pred, gold, pi, gi)
	all, _ := keyIdx(gold, nil)
	allPred := make([]int, len(all))
	for k, g := range all {
		allPred[k] = matchColumn(pred, gold, g)
	}
	ex, _, _ := rowF1(pred, gold, allPred, all)
	s.EX = ex == 1
	return s
}

// reason says why a non-perfect score fell short.
func (s scores) reason(predRows, goldRows int) string {
	var why []string
	if predRows != goldRows {
		why = append(why, fmt.Sprintf("row count %d vs %d", predRows, goldRows))
	}
	if len(s.Missing) > 0 {
		why = append(why, fmt.Sprintf("missing key columns %v", s.Missing))
	}
	if len(why) == 0 {
		why = append(why, "values differ")
	}
	return strings.Join(why, "; ")
}

// rowF1 matches pred rows (columns pi) against gold rows (columns gi) as multisets of tuples.
func rowF1(pred, gold store.Rows, pi, gi []int) (f1, precision, recall float64) {
	left := map[string]int{}
	for _, row := range gold.Rows {
		left[tuple(row, gi)]++
	}
	matched := 0
	for _, row := range pred.Rows {
		if t := tuple(row, pi); left[t] > 0 {
			left[t]--
			matched++
		}
	}
	precision = float64(matched) / float64(len(pred.Rows))
	recall = float64(matched) / float64(len(gold.Rows))
	if matched > 0 {
		f1 = 2 * precision * recall / (precision + recall)
	}
	return f1, precision, recall
}

// diffRows lists up to 5 gold-only ("- ") and 5 pred-only ("+ ") tuples over the columns score compared (pi, gi),
// same multiset logic as rowF1.
func diffRows(pred, gold store.Rows, pi, gi []int) []string {
	left := map[string]int{}
	for _, row := range gold.Rows {
		left[tuple(row, gi)]++
	}
	var extra []string
	for _, row := range pred.Rows {
		if t := tuple(row, pi); left[t] > 0 {
			left[t]--
		} else {
			extra = append(extra, t)
		}
	}
	var missing []string
	for t, n := range left {
		for range n {
			missing = append(missing, t)
		}
	}
	var out []string
	for _, side := range []struct {
		sign string
		ts   []string
	}{{"- ", missing}, {"+ ", extra}} {
		slices.Sort(side.ts)
		for _, t := range side.ts[:min(len(side.ts), 5)] {
			out = append(out, side.sign+strings.ReplaceAll(t, "\x1f", " | "))
		}
	}
	return out
}

// multisetF1 is the F1 of two sorted value multisets.
func multisetF1(pred, gold []string) float64 {
	n := shared(pred, gold)
	if n == 0 {
		return 0
	}
	return 2 * float64(n) / float64(len(pred)+len(gold))
}

// keyIdx returns the indexes of keys in r's columns (case-insensitive), or every column when keys is empty.
func keyIdx(r store.Rows, keys []string) ([]int, error) {
	if len(keys) == 0 {
		idx := make([]int, len(r.Columns))
		for i := range idx {
			idx[i] = i
		}
		return idx, nil
	}
	idx := make([]int, len(keys))
	for k, key := range keys {
		i := slices.IndexFunc(r.Columns, func(c string) bool { return strings.EqualFold(c, key) })
		if i < 0 {
			return nil, fmt.Errorf("key column %q not in expected_sql columns %v", key, r.Columns)
		}
		idx[k] = i
	}
	return idx, nil
}

// matchColumn returns the pred column for gold column g: same name, else identical values, else most shared values.
func matchColumn(pred, gold store.Rows, g int) int {
	if i := slices.IndexFunc(pred.Columns, func(c string) bool { return strings.EqualFold(c, gold.Columns[g]) }); i >= 0 {
		return i
	}
	want := column(gold, g)
	best, bestN := 0, -1
	for i := range pred.Columns {
		got := column(pred, i)
		if strings.Join(got, "\x1f") == strings.Join(want, "\x1f") {
			return i
		}
		if n := shared(got, want); n > bestN {
			best, bestN = i, n
		}
	}
	return best
}

// shared counts values common to two sorted multisets.
func shared(a, b []string) int {
	n := 0
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch strings.Compare(a[i], b[j]) {
		case 0:
			n, i, j = n+1, i+1, j+1
		case -1:
			i++
		default:
			j++
		}
	}
	return n
}

// column returns column i's normalized values, sorted.
func column(r store.Rows, i int) []string {
	vals := make([]string, len(r.Rows))
	for j, row := range r.Rows {
		vals[j] = norm(row[i])
	}
	slices.Sort(vals)
	return vals
}

// tuple returns the normalized values of row at idx, joined.
func tuple(row []*string, idx []int) string {
	vals := make([]string, len(idx))
	for k, i := range idx {
		vals[k] = norm(row[i])
	}
	return strings.Join(vals, "\x1f")
}

func norm(v *string) string {
	if v == nil {
		return "\x00NULL"
	}
	if f, err := strconv.ParseFloat(*v, 64); err == nil {
		return strconv.FormatFloat(f, 'f', 2, 64)
	}
	return *v
}

// loadCases reads every file matching pattern: .yaml (wms3pl format) or JSONL.
func loadCases(pattern, only string) ([]evalCase, error) {
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	var cases []evalCase
	for _, path := range paths {
		got, err := loadFile(path)
		if err != nil {
			return nil, err
		}
		for _, c := range got {
			if only == "" || c.ID == only {
				cases = append(cases, c)
			}
		}
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no cases in %s (only=%q)", pattern, only)
	}
	return cases, nil
}

func loadFile(path string) ([]evalCase, error) {
	if ext := filepath.Ext(path); ext == ".yaml" || ext == ".yml" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var y yamlFile
		if err := yaml.Unmarshal(b, &y); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		cases := make([]evalCase, len(y.Queries))
		for i, q := range y.Queries {
			cases[i] = evalCase{ID: q.ID, Tags: []string{q.Tier},
				Turns: []turn{{q.Question, strings.TrimSpace(q.GroundTruthSQL), q.KeyColumns, q.RowRange, q.AltSQL, q.Ambiguous}}}
		}
		return cases, nil
	}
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
		cases = append(cases, c)
	}
	return cases, sc.Err()
}

// loadResults reads an earlier run's output keyed by "id/turn"; empty path = none.
func loadResults(path string) (map[string]result, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	rs := map[string]result{}
	for n, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r result
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n+1, err)
		}
		rs[fmt.Sprintf("%s/%d", r.ID, r.Turn)] = r
	}
	return rs, nil
}

// merge returns each scored "id/turn" key's pass count over runs; the runs must score the same keys.
func merge(runs []map[string]result) (map[string]int, error) {
	pass := map[string]int{}
	for n, run := range runs {
		scored := 0
		for k, r := range run {
			if r.Pass == nil {
				continue
			}
			scored++
			if n > 0 {
				if _, ok := pass[k]; !ok {
					return nil, fmt.Errorf("run %d scores %s, run 1 does not", n+1, k)
				}
			} else {
				pass[k] = 0
			}
			if *r.Pass {
				pass[k]++
			}
		}
		if scored != len(pass) {
			return nil, fmt.Errorf("run %d scores %d cases, run 1 scores %d", n+1, scored, len(pass))
		}
	}
	return pass, nil
}

// mergeReport (-merge) prints pass@all/any/majority and the flip list over the runs in paths.
func mergeReport(paths []string) {
	var runs []map[string]result
	for _, p := range paths {
		if p == "" {
			log.Fatal("-merge: empty path in the list")
		}
		run, err := loadResults(p)
		if err != nil {
			log.Fatal(err)
		}
		runs = append(runs, run)
	}
	pass, err := merge(runs)
	if err != nil {
		log.Fatal(err)
	}
	n := len(runs)
	var all, anyP, maj int
	var flips []string
	for k, c := range pass {
		if c == n {
			all++
		}
		if c > 0 {
			anyP++
		}
		if c*2 > n {
			maj++
		}
		if c > 0 && c < n {
			flips = append(flips, fmt.Sprintf("%-24s %d/%d", k, c, n))
		}
	}
	slices.Sort(flips)
	fmt.Printf("keys=%d runs=%d pass@all=%d pass@any=%d majority=%d flips=%d\n", len(pass), n, all, anyP, maj, len(flips))
	for _, f := range flips {
		fmt.Println(f)
	}
}

// printTags prints one scored line per tag (plus "all") over rs.
func printTags(rs []result) {
	pass, near, ex, agentErr, scored := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	plat, platOn := map[string]int{}, false
	f1, colF1 := map[string]float64{}, map[string]float64{}
	for _, r := range rs {
		if r.Pass == nil {
			continue
		}
		for _, tag := range append([]string{"all"}, r.Tags...) {
			scored[tag]++
			f1[tag] += r.F1
			colF1[tag] += r.ColF1
			if *r.Pass {
				pass[tag]++
			}
			if r.Near {
				near[tag]++
			}
			if r.EX {
				ex[tag]++
			}
			if r.AgentError != "" {
				agentErr[tag]++
			}
			if r.Platform != nil {
				platOn = true
				if *r.Platform {
					plat[tag]++
				}
			}
		}
	}
	for _, tag := range slices.Sorted(maps.Keys(scored)) {
		n := float64(scored[tag])
		pl := ""
		if platOn {
			pl = fmt.Sprintf(" platform=%d (%.0f%%)", plat[tag], 100*float64(plat[tag])/n)
		}
		fmt.Printf("%-4s n=%-3d pass=%d (%.0f%%) near=%d (%.0f%%) ex=%d (%.0f%%) mean_f1=%.3f mean_col_f1=%.3f agent_errors=%d%s\n", tag, scored[tag],
			pass[tag], 100*float64(pass[tag])/n, near[tag], 100*float64(near[tag])/n, ex[tag], 100*float64(ex[tag])/n, f1[tag]/n, colF1[tag]/n, agentErr[tag], pl)
	}
}

func summarize(rs []result, priceIn, priceOut float64) {
	var tok, tools, models, secs []float64
	fired := map[string]int{}
	var promptTok, outTok int32
	for _, r := range rs {
		promptTok += r.PromptTok
		outTok += r.OutTok
		tok = append(tok, float64(r.PromptTok+r.OutTok))
		tools = append(tools, float64(len(r.Tools)))
		models = append(models, float64(r.ModelCalls))
		secs = append(secs, r.Secs)
		seen := map[string]bool{}
		for _, t := range r.Tools {
			if !seen[t] {
				seen[t] = true
				fired[t]++
			}
		}
	}
	fmt.Printf("\nturns=%d  median: tokens=%.0f tool_calls=%.0f model_calls=%.0f latency=%.1fs\n",
		len(rs), median(tok), median(tools), median(models), median(secs))
	fmt.Printf("total tokens: prompt=%d output=%d\n", promptTok, outTok)
	const fullTurns = 226                                                 // ponytail: wms3pl-corrected case count; derive from case files if the set changes
	cost := (float64(promptTok)*priceIn + float64(outTok)*priceOut) / 1e6 // every prompt token at full input rate; caching never discounted
	perTurn := cost / float64(max(len(rs), 1))
	fmt.Printf("cost: $%.4f total, $%.5f/turn, projected full run (%d turns) $%.2f\n",
		cost, perTurn, fullTurns, perTurn*fullTurns)
	fmt.Println("full:")
	printTags(rs)
	var clean []result
	for _, r := range rs {
		if !r.Ambiguous {
			clean = append(clean, r)
		}
	}
	fmt.Printf("clean (excludes %d ambiguous cases):\n", len(rs)-len(clean))
	printTags(clean)
	hdr := false
	for _, r := range rs {
		if !r.Near {
			continue
		}
		if !hdr {
			fmt.Println("near:")
			hdr = true
		}
		fmt.Printf("%-24s t%d\n", r.ID, r.Turn)
		for _, d := range r.Diff {
			fmt.Println("    " + d)
		}
	}
	for _, t := range slices.Sorted(maps.Keys(fired)) {
		fmt.Printf("fires %-16s %.0f%% of turns\n", t, 100*float64(fired[t])/float64(len(rs)))
	}
}

// shortcutReport (-shortcut) needs no LLM: per gold turn it sizes the context card (and counts turns whose
// tables the token budget cut), then runs the top qa_pair's SQL against gold to see how often a golden
// shortcut at each distance would be right. A qa_pair very close to the question is a leakage warning.
func shortcutReport(ctx context.Context, tools *sqlingest.Tools, st *store.Store, cases []evalCase, want map[string]store.Rows) {
	const leak = 0.15
	edges := []float64{0.1, 0.2, 0.3, 0.4}
	names := []string{"<0.1", "<0.2", "<0.3", "<0.4", ">=0.4", "none"}
	n, pass := make([]int, len(names)), make([]int, len(names))
	var toks []float64
	drops, droppedSum := 0, 0
	for _, c := range cases {
		for _, t := range c.turns() {
			if t.ExpectedSQL == "" {
				continue
			}
			card, dropped, err := tools.BuildCard(ctx, t.Question)
			if err != nil {
				log.Fatalf("%s: card: %v", c.ID, err)
			}
			toks = append(toks, float64(len(card)/4))
			droppedSum += dropped
			if dropped > 0 {
				drops++
			}
			hits, err := st.Search(ctx, store.QueryPrefix+t.Question, []string{"qa_pair"}, 1)
			if err != nil {
				log.Fatalf("%s: search: %v", c.ID, err)
			}
			b, ok := len(names)-1, false // bucket "none" unless a hit with SQL runs and matches
			if len(hits) > 0 {
				d := hits[0].Distance
				b = slices.IndexFunc(edges, func(e float64) bool { return d < e })
				if b < 0 {
					b = len(edges)
				}
				if d < leak {
					fmt.Printf("%-24s LEAK qa_pair at distance %.3f: %q\n", c.ID, d, hits[0].Content)
				}
				sql, _ := hits[0].Metadata["sql"].(string)
				if got, err := tools.Query(ctx, sql); sql != "" && err == nil {
					ok = score(got, want[t.ExpectedSQL], t.KeyColumns).F1 == 1
				}
			}
			n[b]++
			if ok {
				pass[b]++
			}
		}
	}
	fmt.Printf("\ncard tokens (est. bytes/4, budget cut tables in %d of %d turns, mean %.2f dropped/turn): p50=%.0f p90=%.0f max=%.0f\n",
		drops, len(toks), float64(droppedSum)/float64(max(len(toks), 1)), pctl(toks, 0.5), pctl(toks, 0.9), pctl(toks, 1))
	fmt.Println("golden shortcut: top qa_pair distance bucket, turns, pass")
	for i, name := range names {
		fmt.Printf("%-6s n=%-4d pass=%d (%.0f%%)\n", name, n[i], pass[i], 100*float64(pass[i])/float64(max(n[i], 1)))
	}
}

// pctl returns the p-quantile (0..1) of xs, nearest-rank.
func pctl(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Sorted(slices.Values(xs))
	return s[min(int(p*float64(len(s))), len(s)-1)]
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

func verdict(r result) string {
	switch p := r.Pass; {
	case r.AgentError != "":
		return "ERR"
	case p == nil:
		return "-"
	case *p:
		return "PASS"
	case r.Near:
		return "NEAR"
	}
	return "FAIL"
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
