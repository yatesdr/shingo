package schemadump

import (
	"fmt"
	"os/exec"
	"strings"
)

// Vintage is one historical baseline to build an aged Edge database from,
// read from git (BaselineFromGit): no plant access, nothing to keep in sync,
// and re-runnable in CI. Why says what the vintage can see.
type Vintage struct {
	Rev string
	Why string
}

// Vintages are the baselines TestSchemaConvergesAcrossVintages builds. The
// list should hold one on the far side of the most recent table rebuild: a
// rebuild migration decides whether to run by reading the live table's shape,
// so a database past it takes its early return and misses any column it adds
// on the way, which every older vintage, taking the rebuilt path, cannot see.
// Scar: schemadump-vintage-past-rebuild
var Vintages = []Vintage{
	{
		Rev: "71d1d149",
		Why: "the far side of the 2026-07-25 v33 style_node_claims rebuild (2026-08-22) — a " +
			"database of this vintage took that rebuild's early return, so it was " +
			"the only vintage that can see a column addition that lives inside the rebuild",
	},
	{
		Rev: "06da8cdf^",
		Why: "before the structured queue codes landed (06da8cdf, 2026-07-19) — the most recent " +
			"shape change to reach a fresh edge through the baseline CREATE TABLE",
	},
	{
		Rev: "f446fda7",
		Why: "the oldest revision at which the baseline lives at its current path (2026-04-29) — " +
			"the deepest upgrade this can build without also chasing the Phase-6.0b file move",
	},
}

// baselinePaths are the places Edge's baseline DDL has lived, newest first.
var baselinePaths = []string{
	"shingo-edge/store/schema/sqlite_ddl.go",
	"shingo-edge/store/schema.go",
}

// BaselineFromGit reads a historical baseline DDL out of the repository at rev.
func BaselineFromGit(repoRoot, rev string) (string, error) {
	var errs []string
	for _, p := range baselinePaths {
		cmd := exec.Command("git", "show", rev+":"+p)
		cmd.Dir = repoRoot
		out, err := cmd.Output()
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p, err))
			continue
		}
		ddl, err := extractDDLConst(string(out))
		if err != nil {
			return "", fmt.Errorf("%s at %s: %w", p, rev, err)
		}
		return ddl, nil
	}
	// A revision that is absent is a different failure from one whose file
	// cannot be parsed, and says so (missingRevisionHint).
	if !revisionExists(repoRoot, rev) {
		return "", fmt.Errorf("%s", missingRevisionHint(rev))
	}
	return "", fmt.Errorf("no baseline DDL found at %s (tried %s)", rev, strings.Join(errs, "; "))
}

// extractDDLConst pulls the raw-string body out of the baseline const
// declaration. Match on the shape — a const whose value is a backtick-quoted
// literal containing CREATE TABLE — rather than on the name, which has moved.
func extractDDLConst(src string) (string, error) {
	rest := src
	for {
		idx := strings.Index(rest, "const ")
		if idx < 0 {
			return "", fmt.Errorf("no const with a CREATE TABLE raw string")
		}
		rest = rest[idx+len("const "):]
		open := strings.Index(rest, "`")
		if open < 0 {
			continue
		}
		closeIdx := strings.Index(rest[open+1:], "`")
		if closeIdx < 0 {
			return "", fmt.Errorf("unterminated raw string literal")
		}
		ddl := rest[open+1 : open+1+closeIdx]
		if strings.Contains(strings.ToUpper(ddl), "CREATE TABLE") {
			return ddl, nil
		}
		rest = rest[open+1+closeIdx:]
	}
}

// missingRevisionHint is the error for a revision the clone does not hold: a
// shallow checkout, what to fetch, and that it is not a convergence failure.
// PIN: TestBaselineFromGit_AMissingRevisionSaysTheCloneIsShallow
func missingRevisionHint(rev string) string {
	return fmt.Sprintf(
		"revision %s is not present in this clone.\n"+
			"If this is CI: actions/checkout defaults to a SHALLOW clone, where older\n"+
			"commits and tags do not exist, so the workflow needs fetch-depth: 0.\n"+
			"This is NOT a convergence failure — the test could not run at all.", rev)
}

// revisionExists reports whether git can resolve rev at all.
func revisionExists(repoRoot, rev string) bool {
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	cmd.Dir = repoRoot
	return cmd.Run() == nil
}
