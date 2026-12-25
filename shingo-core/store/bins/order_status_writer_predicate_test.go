package bins_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// order_status_writer_predicate_test.go: the WHERE-shape pins on the raw
// `UPDATE orders SET status` writers. A move through the order state machine
// should go through LifecycleService.transition (dispatch/lifecycle.go), whose
// CAS write answers a stale snapshot resurrecting a cancelled order; forbidigo
// matches identifier selectors, not SQL text in a string literal, so it cannot
// see a store function that hand-writes the UPDATE
// (docs/order-state-machine/transitions.md, "What bypasses transition()"). A
// dropped status arm would let a stale writer overwrite a terminal status with
// nothing naming the site. The pins read source text, as
// raw_claim_writer_predicate_test.go does for claimed_by: no database.

// orderStatusWriters are the raw `UPDATE orders SET status` statements.
// mustStatusGuard is the status-arm the WHERE must carry.
var orderStatusWriters = []struct {
	file, fn, mustStatusGuard, why string
}{
	// ── Core: order store ──────────────────────────────────────────────
	{
		file: "../orders.go", fn: "func (db *DB) TerminalizeOrderTx(",
		mustStatusGuard: "AND status <> ALL($4)",
		why:             "The terminal chokepoint's raw status write. The `AND status <> ALL($4)` arm refuses to terminalize a row already in a terminal status — a dropped arm double-terminalizes and writes a second terminal history row. (TerminalizeOrder and TerminalizeOrderWithReason delegate here.)",
	},
	{
		file: "../orders/orders.go", fn: "func UpdateStatusFromWithReasonTx(",
		mustStatusGuard: "AND status=$4 AND asked_vendor_order_id=''",
		why:             "The CAS write transition() rides on. The AND status=$4 arm is the compare-and-swap itself; without it every transition is a blind overwrite and the resurrect incident (stale scanner wrote queued→sourcing over a cancel) is re-opened. The ask arm refuses a row Core is asking the fleet for: only the fleet's answer or an ending moves it.",
	},
	{
		file: "../orders/ask.go", fn: "func FleetYesTx(",
		mustStatusGuard: "WHERE id=$5 AND status=$6 AND asked_vendor_order_id=$2",
		why:             "The fleet's yes, the one write of `dispatched`. Guarded on the status the hand found and on the ask it opened: an order that ended during the create is not resurrected, and its job is cancelled instead.",
	},
	// ── Edge: order store ──────────────────────────────────────────────
	{
		file: "@edge/store/orders/orders.go", fn: "func UpdateStatus(",
		mustStatusGuard: "WHERE id=?",
		why:             "Edge's id-scoped status write. Edge statuses mirror Core's machine for the operator board; a dropped WHERE re-stamps the whole board.",
	},
	{
		file: "@edge/store/orders/core_word.go", fn: "func ApplyCoreWord(",
		mustStatusGuard: "WHERE id = ? AND core_version < ?",
		why:             "The Edge's versioned applier: Core's word written only when newer than the last applied. Without the version compare a late or repeated word moves the row back, which is the mirror disagreeing with Core again.",
	},
}

// TestOrderStatusWritersKeepTheirScope pins each writer's WHERE shape as it
// stands: the function body must contain the raw status UPDATE and the named
// guard, so a widening (a dropped `AND status=$N`) or a narrowing fails and
// names the function.
//
// MUTATION: drop `AND status=$4` from UpdateStatusFromWithReasonTx's statement
// and its row fails.
func TestOrderStatusWritersKeepTheirScope(t *testing.T) {
	t.Parallel()
	for _, w := range orderStatusWriters {
		body := readBody(t, resolveRowFile(t, w.file), w.fn)
		if !orderStatusWriteRE.MatchString(stripGoComments(body)) {
			t.Errorf("%s (%s) no longer hand-writes a status UPDATE — if the writer moved to a "+
				"guarded primitive, repoint this guard rather than deleting it", w.fn, w.file)
		}
		if !strings.Contains(body, w.mustStatusGuard) {
			t.Errorf("%s (%s) lost its scoping: WHERE must contain %q.\n\n%s",
				w.fn, w.file, w.mustStatusGuard, w.why)
		}
	}
}

// orderStatusWriteRE matches `UPDATE orders SET status`, tolerant of
// SQL's whitespace (a statement split across lines of a raw string is the
// common spelling here) and case.
var orderStatusWriteRE = regexp.MustCompile(`(?i)\bUPDATE\s+orders\s+SET\s+status\b`)

// orderStatusCensusExempt are the non-test files allowed to write a status
// outside the rows above, each with its reason. Legacy migrations are exempt by
// file rule (isLegacyMigration), not listed here.
var orderStatusCensusExempt = map[string]string{
	"shingo-core/internal/testdb/testdb.go": "SeedOrderStatus is a test fixture: internal/testdb is imported only by _test.go files and the test harness, and it seeds a status deliberately so a test can start mid-machine",
}

// TestOrderStatusWritersAreAllAccountedFor walks every non-test Go file in
// the five modules and fails when a raw status UPDATE appears in a file with
// no row above — the same census raw_claim_writer_predicate_test.go runs for
// claimed_by. Legacy migrations are exempt by file: one-shot data repairs die
// with their migration. An exemption that no longer matches fails too.
func TestOrderStatusWritersAreAllAccountedFor(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	pinned := map[string]bool{}
	for _, w := range orderStatusWriters {
		pinned[resolveRowFile(t, w.file)] = true
	}
	used := map[string]bool{}
	for _, f := range repoGoFiles(t, root) {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		// COMMENT-ONLY MENTIONS DO NOT COUNT (see the claimed_by twin).
		if !orderStatusWriteRE.MatchString(stripGoComments(string(b))) {
			continue
		}
		rel := repoRel(t, root, f)
		if pinned[f] || isLegacyMigration(rel) {
			continue
		}
		if _, ok := orderStatusCensusExempt[rel]; ok {
			used[rel] = true
			continue
		}
		t.Errorf("%s writes UPDATE orders SET status and has no row in orderStatusWriters — "+
			"an unwatched raw status writer is how the state machine grows a second spelling. "+
			"Route the write through transition(), or add a row", rel)
	}
	for rel, why := range orderStatusCensusExempt {
		if !used[rel] {
			t.Errorf("orderStatusCensusExempt names %s (%s), but it no longer writes a status — "+
				"a dead exemption reads as coverage; delete the entry", rel, why)
		}
	}
}

// repoRoot is the directory holding go.work and the five modules. Found by
// walking up from the test's working directory rather than by a relative
// literal, so the guard reads the same tree in the main checkout, any
// worktree (whatever its folder is called) and CI. It fails rather than
// skips when the Edge module is absent: a census that silently walks one
// module passes on half the tree.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	testutil.MustNoErr(t, err, "resolve cwd")
	for {
		if fileExists(filepath.Join(dir, "go.work")) &&
			fileExists(filepath.Join(dir, "shingo-core", "go.mod")) &&
			fileExists(filepath.Join(dir, "shingo-edge", "go.mod")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no ancestor of the test directory holds go.work + shingo-core + shingo-edge — " +
				"these guards census both modules and cannot run on half a checkout")
		}
		dir = parent
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// resolveRowFile maps a row's file to an absolute path. "@edge/..." is rooted
// at the repo's shingo-edge module; anything else is relative to this package.
func resolveRowFile(t *testing.T, file string) string {
	t.Helper()
	if rest, ok := strings.CutPrefix(file, "@edge/"); ok {
		return filepath.Join(repoRoot(t), "shingo-edge", filepath.FromSlash(rest))
	}
	abs, err := filepath.Abs(filepath.FromSlash(file))
	if err != nil {
		t.Fatalf("resolve %s: %v", file, err)
	}
	return abs
}

// censusModules are the five go.work modules; both censuses walk all of them.
var censusModules = []string{"protocol", "shared", "shingo-core", "shingo-edge", "integration"}

// repoGoFiles is every non-test .go file in the five modules (testdata and
// node_modules skipped). Fails when the walk comes back implausibly small.
func repoGoFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, mod := range censusModules {
		err := filepath.WalkDir(filepath.Join(root, mod), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "node_modules" {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
				out = append(out, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", mod, err)
		}
	}
	if len(out) < 500 {
		t.Fatalf("walked only %d non-test .go files under %s — a census that walks nothing passes on nothing", len(out), root)
	}
	return out
}

// repoRel is f relative to the repo root, slash-separated.
func repoRel(t *testing.T, root, f string) string {
	t.Helper()
	rel, err := filepath.Rel(root, f)
	if err != nil {
		t.Fatalf("rel %s: %v", f, err)
	}
	return filepath.ToSlash(rel)
}

// isLegacyMigration is the by-file exemption both censuses share: a
// migrations.go chain file or anything under a migrations/ directory.
func isLegacyMigration(rel string) bool {
	return strings.HasSuffix(rel, "/migrations.go") || strings.Contains(rel, "/migrations/")
}
