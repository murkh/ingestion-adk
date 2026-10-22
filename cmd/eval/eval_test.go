package main

import (
	"math"
	"slices"
	"strconv"
	"testing"

	"ingestion-adk/internal/store"
)

func rows(cols []string, vals ...[]string) store.Rows {
	r := store.Rows{Columns: cols}
	for _, row := range vals {
		cells := make([]*string, len(row))
		for i := range row {
			if row[i] != "NULL" {
				cells[i] = &row[i]
			}
		}
		r.Rows = append(r.Rows, cells)
	}
	return r
}

func TestCheckRows(t *testing.T) {
	for _, c := range []struct {
		n   int
		rng []int
		ok  bool
	}{{0, nil, false}, {0, []int{0, 5}, false}, {3, nil, true}, {3, []int{1, 5}, true}, {6, []int{1, 5}, false}, {1, []int{2, 5}, false}} {
		if err := checkRows(c.n, c.rng); (err == nil) != c.ok {
			t.Errorf("checkRows(%d, %v) = %v, want ok=%v", c.n, c.rng, err, c.ok)
		}
	}
}

func TestAnswerSQL(t *testing.T) {
	ans := "There are 6339 rows.\n\n```sql\nSELECT a FROM t\n```\n\nTotal:\n```SQL\nSELECT count(*) FROM t\n```"
	if m := answerSQL.FindStringSubmatch(ans); m == nil || m[1] != "SELECT a FROM t\n" {
		t.Errorf("answerSQL = %q, want first block", m)
	}
	if answerSQL.MatchString("no code here") {
		t.Error("answerSQL matched an answer without a sql block")
	}
}

func TestScore(t *testing.T) {
	gold := rows([]string{"wh", "n"}, []string{"A", "3"}, []string{"B", "5"}, []string{"B", "NULL"})
	for name, c := range map[string]struct {
		pred store.Rows
		keys []string
		f1   float64
	}{
		"reordered rows, columns and names": {rows([]string{"cnt", "warehouse"}, []string{"5", "B"}, []string{"NULL", "B"}, []string{"3", "A"}), nil, 1},
		"extra column, numeric format":      {rows([]string{"id", "wh", "n"}, []string{"1", "A", "3.00"}, []string{"2", "B", "5"}, []string{"3", "B", "NULL"}), nil, 1},
		"duplicate counted":                 {rows([]string{"wh", "n"}, []string{"A", "3"}, []string{"A", "5"}, []string{"B", "NULL"}), nil, 2.0 / 3},
		"missing row":                       {rows([]string{"wh", "n"}, []string{"A", "3"}, []string{"B", "5"}), nil, 0.8},
		"wrong value":                       {rows([]string{"wh", "n"}, []string{"A", "4"}, []string{"B", "5"}, []string{"B", "NULL"}), nil, 2.0 / 3},
		"wrong value outside key columns":   {rows([]string{"wh", "n"}, []string{"A", "4"}, []string{"B", "5"}, []string{"B", "NULL"}), []string{"wh"}, 1},
		"empty pred":                        {rows([]string{"wh", "n"}), nil, 0},
	} {
		if s := score(c.pred, gold, c.keys); math.Abs(s.F1-c.f1) > 1e-9 {
			t.Errorf("%s: f1 = %v, want %v", name, s.F1, c.f1)
		}
	}
	if s := score(rows([]string{"a"}), rows([]string{"a"}), nil); s.F1 != 1 || !s.EX {
		t.Errorf("both empty: %+v, want f1 1 and ex", s)
	}

	// Key-column F1 1 but a non-key column wrong: pass, not EX.
	if s := score(rows([]string{"wh", "n"}, []string{"A", "4"}, []string{"B", "5"}, []string{"B", "NULL"}), gold, []string{"wh"}); s.EX || s.F1 != 1 {
		t.Errorf("non-key value wrong: %+v, want f1 1 and not ex", s)
	}
	// Right rows, key column "n" absent: row F1 0, column F1 gives half credit, reason names the column.
	s := score(rows([]string{"wh", "code"}, []string{"A", "x"}, []string{"B", "y"}, []string{"B", "z"}), gold, nil)
	if s.F1 != 0 || math.Abs(s.ColF1-0.5) > 1e-9 || len(s.Missing) != 1 || s.Missing[0] != "n" {
		t.Errorf("missing column: %+v", s)
	}
	if got, want := s.reason(3, 3), "missing key columns [n]"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
	// A constant gold column (the flag filtered on) may be left out.
	flagged := rows([]string{"wh", "fragile"}, []string{"A", "t"}, []string{"B", "t"})
	if s := score(rows([]string{"wh"}, []string{"B"}, []string{"A"}), flagged, nil); s.F1 != 1 || len(s.Missing) != 0 || s.EX {
		t.Errorf("constant column omitted: %+v, want f1 1, nothing missing, not ex", s)
	}
	// A one-row gold is constant by definition but never implied: a wrong scalar fails, same name or aliased.
	for _, pred := range []store.Rows{rows([]string{"n"}, []string{"7"}), rows([]string{"cnt"}, []string{"7"})} {
		if s := score(pred, rows([]string{"n"}, []string{"42"}), nil); s.F1 != 0 || len(s.Missing) != 1 {
			t.Errorf("wrong scalar %v: %+v, want f1 0, n missing", pred.Columns, s)
		}
	}
	// Same name, zero overlap, multi-row constant gold: missing, not implied.
	if s := score(rows([]string{"wh", "fragile"}, []string{"A", "f"}, []string{"B", "f"}), flagged, nil); len(s.Missing) != 1 || s.F1 != 0 {
		t.Errorf("same-name constant mismatch: %+v, want fragile missing, f1 0", s)
	}
	// Alias with same rows and one rounded value: not missing, row F1 still counts the diff.
	prod := rows([]string{"sku", "qty"}, []string{"a", "1.00"}, []string{"b", "2.00"}, []string{"c", "3.00"})
	s = score(rows([]string{"product_id", "qty"}, []string{"a", "1"}, []string{"b", "2"}, []string{"c", "3.5"}), prod, nil)
	if len(s.Missing) != 0 || math.Abs(s.F1-2.0/3) > 1e-9 || s.ColF1 < 0.8 {
		t.Errorf("alias with near values: %+v, want nothing missing, f1 2/3", s)
	}
	// No pred column shares any value with gold column "sku": missing.
	s = score(rows([]string{"product_id", "qty"}, []string{"x", "1"}, []string{"y", "2"}, []string{"z", "3"}), prod, nil)
	if len(s.Missing) != 1 || s.Missing[0] != "sku" {
		t.Errorf("zero overlap: %+v, want sku missing", s)
	}
	// Near: 19 of 20 rows right, F1 < 1 but col F1 >= 0.9 and nothing missing.
	var g, p [][]string
	for i := range 20 {
		g = append(g, []string{strconv.Itoa(i)})
		p = append(p, []string{strconv.Itoa(i)})
	}
	p[19][0] = "99"
	if s := score(rows([]string{"id"}, p...), rows([]string{"id"}, g...), nil); s.F1 >= 1 || s.ColF1 < 0.9 || len(s.Missing) != 0 {
		t.Errorf("near: %+v, want f1 < 1, col_f1 >= 0.9, nothing missing", s)
	}
	// alt_sql: the best-scoring gold wins; a tie keeps the expected SQL.
	alt := rows([]string{"wh", "n"}, []string{"A", "4"}, []string{"B", "5"}, []string{"B", "NULL"})
	pred := rows([]string{"wh", "n"}, []string{"A", "4"}, []string{"B", "5"}, []string{"B", "NULL"})
	if s, used := bestScore(pred, []store.Rows{gold, alt}, nil); used != 1 || s.F1 != 1 {
		t.Errorf("bestScore = %+v used %d, want f1 1 from alt 1", s, used)
	}
	if _, used := bestScore(gold, []store.Rows{gold, gold}, nil); used != 0 {
		t.Errorf("bestScore tie used %d, want 0", used)
	}
	if got, want := (scores{}).reason(2, 3), "row count 2 vs 3"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
	if _, err := keyIdx(gold, []string{"missing"}); err == nil {
		t.Error("keyIdx: want error for a key column gold lacks")
	}
}

func TestPlatformMatch(t *testing.T) {
	ab := rows([]string{"k", "v"}, []string{"A", "1"}, []string{"B", "2"})
	status := rows([]string{"no", "status"}, []string{"1", "created"}, []string{"2", "created"})
	for name, c := range map[string]struct {
		pred, gold store.Rows
		keys       []string
		want       bool
	}{
		"row order":              {rows([]string{"k", "v"}, []string{"B", "2"}, []string{"A", "1"}), ab, nil, true},
		"row count differs":      {rows([]string{"k", "v"}, []string{"A", "1"}), ab, nil, false},
		"renamed columns":        {rows([]string{"x", "y"}, []string{"B", "2"}, []string{"A", "1"}), ab, nil, true},
		"wrong pairing":          {rows([]string{"x", "y"}, []string{"A", "2"}, []string{"B", "1"}), ab, nil, false},
		"constant key dropped":   {rows([]string{"no"}, []string{"2"}, []string{"1"}), status, nil, true},
		"constant key differs":   {rows([]string{"no", "status"}, []string{"1", "shipped"}, []string{"2", "shipped"}), status, nil, false},
		"single row missing key": {rows([]string{"no"}, []string{"1"}), rows([]string{"no", "status"}, []string{"1", "created"}), nil, false},
		"trailing zeros":         {rows([]string{"n"}, []string{"100.00"}), rows([]string{"n"}, []string{"100"}), nil, true},
		"float noise":            {rows([]string{"n"}, []string{"8699.961999999998"}), rows([]string{"n"}, []string{"8699.962"}), nil, true},
		"close numbers differ":   {rows([]string{"n"}, []string{"0.123"}), rows([]string{"n"}, []string{"0.124"}), nil, false},
		"midnight timestamp":     {rows([]string{"d"}, []string{"2026-01-01 00:00:00"}), rows([]string{"d"}, []string{"2026-01-01"}), nil, true},
		"timestamp with time":    {rows([]string{"d"}, []string{"2026-01-01 10:00:00"}), rows([]string{"d"}, []string{"2026-01-01"}), nil, false},
		"null vs null":           {rows([]string{"n"}, []string{"NULL"}), rows([]string{"n"}, []string{"NULL"}), nil, true},
		"null vs zero":           {rows([]string{"n"}, []string{"0"}), rows([]string{"n"}, []string{"NULL"}), nil, false},
		"key columns only":       {rows([]string{"k", "v"}, []string{"A", "9"}, []string{"B", "9"}), ab, []string{"k"}, true},
	} {
		if got, why := platformMatch(c.pred, c.gold, c.keys); got != c.want {
			t.Errorf("%s: got %v (%s), want %v", name, got, why, c.want)
		}
	}
}

func TestCanon(t *testing.T) {
	for in, want := range map[string]string{"100": "100", "100.0": "100", "-0": "0", "NaN": "nan", "1.5e3": "1500", "abc": "abc", "2026-01-01 00:00:00+00": "2026-01-01"} {
		if got := canon(&in); got != want {
			t.Errorf("canon(%q) = %q, want %q", in, got, want)
		}
	}
	if canon(nil) != "\x00NULL" {
		t.Error("nil")
	}
}

func TestMerge(t *testing.T) {
	yes, no := true, false
	run := func(a, b, c *bool) map[string]result {
		return map[string]result{"a/1": {Pass: a}, "b/1": {Pass: b}, "c/1": {Pass: c}, "u/1": {}}
	}
	got, err := merge([]map[string]result{run(&yes, &yes, &no), run(&yes, &no, &no), run(&yes, &no, &no)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["a/1"] != 3 || got["b/1"] != 1 || got["c/1"] != 0 {
		t.Errorf("merge = %v, want a/1=3 b/1=1 c/1=0 and the unscored key skipped", got)
	}
	other := map[string]result{"a/1": {Pass: &yes}, "b/1": {Pass: &yes}, "x/1": {Pass: &yes}}
	if _, err := merge([]map[string]result{run(&yes, &yes, &no), other}); err == nil {
		t.Error("merge: want error for differing key sets")
	}
}

func TestDiffRows(t *testing.T) {
	gold := rows([]string{"wh", "n"}, []string{"A", "3"}, []string{"B", "5"}, []string{"C", "7"})
	pred := rows([]string{"w", "n"}, []string{"A", "3"}, []string{"B", "6"}, []string{"D", "7"})
	s := score(pred, gold, nil)
	got := diffRows(pred, gold, s.pi, s.gi)
	want := []string{"- B | 5.00", "- C | 7.00", "+ B | 6.00", "+ D | 7.00"}
	if !slices.Equal(got, want) {
		t.Errorf("diffRows = %q, want %q", got, want)
	}
	// An implied constant gold column is skipped by score, so the diff shows only the real extra row.
	flagged := rows([]string{"wh", "active"}, []string{"A", "Y"}, []string{"B", "Y"})
	pred = rows([]string{"wh"}, []string{"A"}, []string{"B"}, []string{"C"})
	s = score(pred, flagged, nil)
	if got := diffRows(pred, flagged, s.pi, s.gi); !slices.Equal(got, []string{"+ C"}) {
		t.Errorf("diffRows with implied column = %q, want [+ C]", got)
	}
}

func TestUnpinned(t *testing.T) {
	for _, q := range []string{"select CURRENT_DATE", "where d < now()", "where ts > localtimestamp", "where d = 'today'::date"} {
		if !unpinned.MatchString(q) {
			t.Errorf("unpinned misses %q", q)
		}
	}
	for _, q := range []string{"where d = DATE '2026-01-01'", "select current_dates_col", "order by n LIMIT 10", "select snow(x)"} {
		if unpinned.MatchString(q) {
			t.Errorf("unpinned hits %q", q)
		}
	}
}
