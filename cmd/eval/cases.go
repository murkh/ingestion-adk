package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/goccy/go-yaml"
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
