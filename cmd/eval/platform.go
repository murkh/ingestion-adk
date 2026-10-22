package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"ingestion-adk/internal/store"
)

// platformMatch ports the platform repo's eval/compare.py compare_result_sets (order-insensitive, no tolerance):
// row-count gate, constant-key relaxation, then a by-name or value-aligned multiset comparison on the key columns.
func platformMatch(pred, gold store.Rows, keys []string) (bool, string) {
	keyCols, _ := keyIdx(gold, keys) // checked when gold was loaded
	if len(gold.Rows) != len(pred.Rows) {
		return false, fmt.Sprintf("row count differs: expected %d, got %d", len(gold.Rows), len(pred.Rows))
	}
	if len(gold.Rows) == 0 {
		return true, "multiset match"
	}
	predIdx := func(name string) int {
		return slices.IndexFunc(pred.Columns, func(c string) bool { return strings.EqualFold(c, name) })
	}
	if len(gold.Rows) > 1 { // GYPRO-88: a column constant across gold rows is a filter constant, not content
		var kept []int
		for _, g := range keyCols {
			if len(slices.Compact(canonCol(gold, g))) != 1 || predIdx(gold.Columns[g]) >= 0 {
				kept = append(kept, g)
			}
		}
		if len(kept) > 0 {
			keyCols = kept
		}
	}
	goldProj := project(gold, keyCols)
	pinned := make([]int, len(keyCols)) // pred column per key, -1 = free
	for k, g := range keyCols {
		pinned[k] = predIdx(gold.Columns[g])
	}
	missing := slices.Index(pinned, -1)
	if missing < 0 {
		predProj := project(pred, pinned)
		if len(gold.Rows) <= 200 {
			return sameMultiset(goldProj, predProj, "")
		}
		g, p := slices.Sorted(slices.Values(goldProj)), slices.Sorted(slices.Values(predProj))
		return sameMultiset(g[:100], p[:100], fmt.Sprintf(" (first-100 slice; row count %d gated)", len(gold.Rows)))
	}

	// Value alignment: each free key takes a distinct unpinned pred column with the same value multiset.
	used := map[int]bool{}
	for _, p := range pinned {
		if p >= 0 {
			used[p] = true
		}
	}
	options := map[int][]int{} // key position → candidate pred columns
	trials := 1
	for k, g := range keyCols {
		if pinned[k] >= 0 {
			continue
		}
		want := canonCol(gold, g)
		for p := range pred.Columns {
			if !used[p] && slices.Equal(canonCol(pred, p), want) {
				options[k] = append(options[k], p)
			}
		}
		if len(options[k]) == 0 {
			return false, fmt.Sprintf("key column %q not value-aligned [no_value_compatible_column]", gold.Columns[keyCols[missing]])
		}
		trials *= len(options[k])
	}
	name := gold.Columns[keyCols[missing]]
	if trials > 500 {
		return false, fmt.Sprintf("key column %q not value-aligned [search_space_too_large]", name)
	}
	free := slices.Sorted(maps.Keys(options))
	var try func(i int) bool
	try = func(i int) bool {
		if i == len(free) {
			ok, _ := sameMultiset(goldProj, project(pred, pinned), "")
			return ok
		}
		for _, p := range options[free[i]] {
			if !used[p] {
				used[p], pinned[free[i]] = true, p
				if try(i + 1) {
					return true
				}
				used[p] = false
			}
		}
		return false
	}
	if try(0) {
		return true, "multiset match (value-aligned)"
	}
	return false, fmt.Sprintf("key column %q not value-aligned [no_row_aligned_assignment]", name)
}

// project returns each row's canonical tuple over cols, joined.
func project(r store.Rows, cols []int) []string {
	out := make([]string, len(r.Rows))
	for i, row := range r.Rows {
		vals := make([]string, len(cols))
		for k, c := range cols {
			vals[k] = canon(row[c])
		}
		out[i] = strings.Join(vals, "\x1f")
	}
	return out
}

// canonCol returns column i's canonical values, sorted.
func canonCol(r store.Rows, i int) []string {
	vals := make([]string, len(r.Rows))
	for j, row := range r.Rows {
		vals[j] = canon(row[i])
	}
	slices.Sort(vals)
	return vals
}

func sameMultiset(gold, pred []string, note string) (bool, string) {
	left := map[string]int{}
	for _, t := range gold {
		left[t]++
	}
	for _, t := range pred {
		if left[t]--; left[t] < 0 {
			return false, "multiset differs" + note
		}
	}
	return true, "multiset match" + note
}

var midnight = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}) 00:00:00(\.0+)?([+-]\d{2}(:\d{2}){0,2})?$`)

// canon is the platform ruler's cell form: numbers to 10 significant figures, a midnight timestamp as its date.
func canon(v *string) string {
	if v == nil {
		return "\x00NULL"
	}
	if f, err := strconv.ParseFloat(*v, 64); err == nil {
		if f != f {
			return "nan"
		}
		// ponytail: float64 rounding, not Python Decimal half-even; differs only on exact decimal ties at the
		// 11th significant digit; port Decimal rounding if that ever matters.
		f2, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'g', 10, 64), 64)
		if f2 == 0 {
			return "0" // also folds -0
		}
		return strconv.FormatFloat(f2, 'f', -1, 64)
	}
	if m := midnight.FindStringSubmatch(*v); m != nil {
		return m[1]
	}
	return *v
}
