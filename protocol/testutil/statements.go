package testutil

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// FirstBegin is the index of the first transaction's BEGIN in stmts, len(stmts)
// with none: where a door's reads end and what it writes starts.
func FirstBegin(stmts []string) int {
	for i, s := range stmts {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(s)), "begin") {
			return i
		}
	}
	return len(stmts)
}

// StatementBreakdown summarises what a counted path sent to its database: the
// total, then each statement kind (SELECT, INSERT, UPDATE, DELETE, BEGIN,
// COMMIT, ...) with its count, then each (kind, table) pair. Its input is the
// statement text a store's QueryCounter recorded, Core's or the Edge's.
//
// It is budget evidence, logged beside a count: the count says a path got
// dearer, the breakdown whether by reads or writes and on which table. The
// table is the first one named after FROM, INTO or UPDATE: right for the
// single-table statements that dominate these paths, and a join's driving table.
func StatementBreakdown(stmts []string) string {
	kinds := map[string]int{}
	tables := map[string]int{}
	for _, s := range stmts {
		k, tbl := classifyStatement(s)
		kinds[k]++
		if tbl != "" {
			tables[k+" "+tbl]++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "total %d", len(stmts))
	for _, k := range sortedKeys(kinds) {
		fmt.Fprintf(&b, " · %s %d", k, kinds[k])
	}
	for _, k := range sortedKeys(tables) {
		fmt.Fprintf(&b, "\n    %-48s %d", k, tables[k])
	}
	return b.String()
}

var (
	leadingComment = regexp.MustCompile(`^(\s*--[^\n]*\n|\s*/\*.*?\*/)*\s*`)
	cteConsumer    = regexp.MustCompile(`(?i)\)\s*(insert|update|delete|select)\b`)
	tableAfter     = regexp.MustCompile(`(?is)\b(?:from|into|update)\s+([a-z_][a-z0-9_.]*)`)
)

func classifyStatement(sql string) (kind, table string) {
	s := leadingComment.ReplaceAllString(sql, "")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return "EMPTY", ""
	}
	kind = strings.ToUpper(strings.TrimRight(fields[0], ";("))
	if kind == "WITH" {
		// A CTE: name it by the statement that consumes it, the last one that
		// follows a closing parenthesis, which is what the database does work for.
		if m := cteConsumer.FindAllStringSubmatch(s, -1); len(m) > 0 {
			kind = "WITH/" + strings.ToUpper(m[len(m)-1][1])
		}
	}
	if m := tableAfter.FindStringSubmatch(s); m != nil {
		table = strings.ToLower(m[1])
	}
	return kind, table
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
