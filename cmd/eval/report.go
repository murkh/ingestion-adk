package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"

	"ingestion-adk/internal/sqlingest"
	"ingestion-adk/internal/store"
)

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
