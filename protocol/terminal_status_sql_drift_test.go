package protocol_test

import (
	"go/ast"
	"go/token"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol"
)

// TestTerminalStatusSQLHasOneSpelling refuses a hand-spelled copy of the
// terminal-status set in SQL anywhere outside protocol/: a query that types
// the four values out agrees with protocol.TerminalStatusSQLList() until a
// terminal status is added or renamed. It flags an IN-list whose members are
// exactly the terminal set; a wider list (store/telemetry's completion set,
// which adds delivered) is a different population and not a copy. Migrations
// (Core's migrations.go and its migration_vN.go files) are exempt: their SQL
// means what it meant when it ran.
func TestTerminalStatusSQLHasOneSpelling(t *testing.T) {
	t.Parallel()

	var terminal []string
	for _, s := range protocol.AllStatuses() {
		if protocol.IsTerminal(s) {
			terminal = append(terminal, string(s))
		}
	}
	sort.Strings(terminal)
	want := strings.Join(terminal, ",")

	inList := regexp.MustCompile(`(?is)\bIN\s*\(\s*((?:'[a-z_]+'\s*,?\s*)+)\)`)
	member := regexp.MustCompile(`'([a-z_]+)'`)
	migration := regexp.MustCompile(`/migration_v\d+\.go$`)

	var found []string
	walkRepoProduction(t, func(rel string, file *ast.File, fset *token.FileSet) {
		if strings.HasPrefix(rel, "protocol/") || strings.HasSuffix(rel, "/migrations.go") || migration.MatchString(rel) {
			return
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			for _, m := range inList.FindAllStringSubmatch(val, -1) {
				var got []string
				for _, v := range member.FindAllStringSubmatch(m[1], -1) {
					got = append(got, v[1])
				}
				sort.Strings(got)
				if strings.Join(got, ",") == want {
					found = append(found, rel+":"+strconv.Itoa(fset.Position(lit.Pos()).Line))
				}
			}
			return true
		})
	})

	if len(found) != 0 {
		t.Errorf("the terminal-status set is spelled out by hand in SQL in %d place(s):\n  %s\n\n"+
			"Splice protocol.TerminalStatusSQLList() instead. A hand-typed copy agrees with the enum "+
			"only until a terminal status changes.", len(found), strings.Join(found, "\n  "))
	}
}
