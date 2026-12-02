package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The hand-copied Edge DDL must not fall behind the real schema. edgeDDL lets
// the seeder's raw INSERT column names be checked without importing the edge
// module, and a copy of only the columns the seeder writes would let a column
// it starts writing fail as if it were a typo. So the copy is held to the whole
// table, against the Edge's committed baseline read as a file (reading a
// checked-in artefact is not the cross-module import edgeDDL avoids).

// edgeBaseline is the Edge's committed baseline, the schema a new edge
// database is born on, relative to this package.
const edgeBaseline = "../../../shingo-edge/store/schema/baseline.sql"

// guardedTables are the tables edgeDDL must mirror COMPLETELY. Others are
// present only to satisfy foreign keys and may stay minimal.
//
// style_node_claims is here because the seeder's coverage gap was found in it
// and it grows most often.
var guardedTables = []string{"style_node_claims", "process_routing_nodes", "process_payloads"}

func TestEdgeDDLMatchesTheEdgeBaseline(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Clean(edgeBaseline))
	if err != nil {
		t.Fatalf("read %s: %v\n(the baseline is committed; regenerate with `make schema-baseline` in shingo-edge)",
			edgeBaseline, err)
	}
	baseline := string(raw)

	for _, table := range guardedTables {
		want, ok := tableColumns(baseline, table)
		if !ok {
			t.Errorf("no CREATE TABLE %s in %s — the baseline or the table name has moved",
				table, edgeBaseline)
			continue
		}
		got, ok := tableColumns(edgeDDL, table)
		if !ok {
			t.Errorf("edgeDDL has no CREATE TABLE %s", table)
			continue
		}
		have := make(map[string]bool, len(got))
		for _, c := range got {
			have[c] = true
		}
		var missing []string
		for _, c := range want {
			if !have[c] {
				missing = append(missing, c)
			}
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			t.Errorf("edgeDDL's %s is missing %d column(s) the real schema has:\n  %s\n\n"+
				"edgeDDL is what makes seed_edge's INSERTs fail loudly on a wrong column name. "+
				"A column it does not declare is one the tripwire cannot guard, so the coverage "+
				"is exactly as wide as this copy — not as wide as the schema. Copy the "+
				"declarations across from %s.",
				table, len(missing), strings.Join(missing, "\n  "), edgeBaseline)
		}
	}
}

// tableColumns returns the column names declared by ddl's CREATE TABLE for
// table, in declaration order.
func tableColumns(ddl, table string) ([]string, bool) {
	re := regexp.MustCompile(`(?is)CREATE TABLE (?:IF NOT EXISTS )?` + regexp.QuoteMeta(table) + `\s*\(`)
	loc := re.FindStringIndex(ddl)
	if loc == nil {
		return nil, false
	}
	// Walk to the matching close paren, so a column with its own parentheses —
	// DEFAULT (datetime('now')), REFERENCES x(y) — does not end the body early.
	depth, start := 1, loc[1]
	end := -1
	for i := start; i < len(ddl); i++ {
		switch ddl[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return nil, false
	}
	return columnNames(ddl[start:end]), true
}

var lineComment = regexp.MustCompile(`--[^\n]*`)

func columnNames(body string) []string {
	body = lineComment.ReplaceAllString(body, "")
	var out []string
	depth, start := 0, 0
	parts := make([]string, 0, 48)
	for i, ch := range body {
		switch ch {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, body[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, body[start:])
	for _, p := range parts {
		p = strings.Join(strings.Fields(p), " ")
		if p == "" {
			continue
		}
		name := strings.Fields(p)[0]
		switch strings.ToUpper(name) {
		case "UNIQUE", "PRIMARY", "FOREIGN", "CHECK", "CONSTRAINT":
			continue
		}
		out = append(out, name)
	}
	return out
}
