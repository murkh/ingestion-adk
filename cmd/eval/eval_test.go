package main

import (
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

func TestSameRows(t *testing.T) {
	gold := rows([]string{"wh", "n"}, []string{"A", "3"}, []string{"B", "5"}, []string{"B", "NULL"})
	for name, c := range map[string]struct {
		pred store.Rows
		want bool
	}{
		"reordered rows, columns and names": {rows([]string{"cnt", "warehouse"}, []string{"5", "B"}, []string{"NULL", "B"}, []string{"3", "A"}), true},
		"extra column, numeric format":      {rows([]string{"id", "wh", "n"}, []string{"1", "A", "3.00"}, []string{"2", "B", "5"}, []string{"3", "B", "NULL"}), true},
		"duplicate counted":                 {rows([]string{"wh", "n"}, []string{"A", "3"}, []string{"A", "5"}, []string{"B", "NULL"}), false},
		"missing row":                       {rows([]string{"wh", "n"}, []string{"A", "3"}, []string{"B", "5"}), false},
		"wrong value":                       {rows([]string{"wh", "n"}, []string{"A", "4"}, []string{"B", "5"}, []string{"B", "NULL"}), false},
	} {
		if got := sameRows(c.pred, gold); got != c.want {
			t.Errorf("%s: sameRows = %v, want %v", name, got, c.want)
		}
	}
}
