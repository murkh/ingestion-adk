package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"ingestion-adk/internal/store"
)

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
