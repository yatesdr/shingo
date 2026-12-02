package audit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// cycle_time_test.go — the drift guards for the cycle-time read.
//
// Neither test needs a database, deliberately: both hold a claim about ANOTHER
// FILE's source, which is where the cycle-time surface's two silent-failure
// modes live. A query that filters on a stale op string returns zero rows and
// renders as an idle plant; a query grained on a column the writer has started
// populating renders one nameless key forever.

// applierSource reads the file that writes the rows this package reads.
func applierSource(t *testing.T) string {
	t.Helper()
	path := filepath.Join("..", "..", "uop", "applier.go")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (these tests hold this package's claims about what the "+
			"applier writes; if the file moved, repoint them rather than deleting them)",
			path, err)
	}
	return string(b)
}

// TestCycleOpMatchesTheApplier pins OpBinUOPDelta to the literal the applier's
// INSERT writes (it reads uop/applier.go). Drift would be invisible: the query
// returns no rows and the page says "no cycles", the reassuring reading.
//
// MUTATION: change OpBinUOPDelta to "bin_uop_deltas"; the test names the
// constant and the file it disagrees with.
func TestCycleOpMatchesTheApplier(t *testing.T) {
	src := applierSource(t)
	if !strings.Contains(src, "'"+OpBinUOPDelta+"'") {
		t.Errorf("uop/applier.go does not write '%s' as an op literal.\n"+
			"OpBinUOPDelta is a restatement of the applier's literal, and if the two "+
			"disagree ListCycleEvents returns no rows and the cycle-time page renders its "+
			"empty state — which reads as an idle plant rather than as a broken filter.",
			OpBinUOPDelta)
	}
}

// TestCycleSurfaceAwaitsTheNodeRegrain pins both halves of a grain mid-move,
// reading uop/applier.go: the applied-delta INSERT must keep writing node_id
// (the only record of where a count changed, unrecoverable later), and must keep
// passing the station into the station_uid position ListCycleEvents reads. The
// surface stays on the station grain until node_id has history: every older row
// is NULL, so a re-grain today would render one nameless key.
//
// MUTATION: drop node_id from the applier's INSERT column list (the first
// half), or move station out of the station_uid position (the second).
func TestCycleSurfaceAwaitsTheNodeRegrain(t *testing.T) {
	src := applierSource(t)

	// The INSERT that writes an APPLIED delta. Located by its op literal so this
	// does not match the observation-row inserts (stale-epoch, payload-mismatch),
	// which are a different shape and are not cycles.
	re := regexp.MustCompile(`(?s)INSERT INTO bin_uop_ledger\s*\n?\s*\(([^)]*)\)[^;]*?'` + OpBinUOPDelta + `'`)
	loc := re.FindStringSubmatchIndex(src)
	if loc == nil {
		t.Fatalf("could not locate the applied-delta INSERT in uop/applier.go — the pattern " +
			"is stale, and a silent miss here would leave this guard passing on nothing " +
			"while the grain question went unwatched")
	}
	cols := src[loc[2]:loc[3]]

	if !regexp.MustCompile(`\bnode_id\b`).MatchString(cols) {
		t.Errorf("the applied-delta INSERT no longer writes node_id.\n\n"+
			"That column is the only record of WHERE a count changed, and it cannot be "+
			"recovered afterwards. Dropping it does not postpone the (node, payload) "+
			"grain, it forecloses it for every row written while the stamp is gone.\n\n"+
			"Columns written: %s", strings.Join(strings.Fields(cols), " "))
	}

	// The station half, scoped to this INSERT's own arguments (between its op
	// literal and its `); err != nil`): `d.PayloadCode, station,` appears at
	// other call sites in applier.go, so a file-wide match would stay green
	// with the station moved out of this slot.
	argsEnd := len(src)
	if n := strings.Index(src[loc[1]:], "); err != nil"); n >= 0 {
		argsEnd = loc[1] + n
	}
	// The pair lands in station_uid only while the column list names
	// station_uid right after payload_code, as the argument list does.
	if !strings.Contains(src[loc[1]:argsEnd], "d.PayloadCode, station,") ||
		!regexp.MustCompile(`\bpayload_code,\s*station_uid,`).MatchString(cols) {
		t.Error("the applier no longer passes the envelope station into the audit INSERT's " +
			"station_uid position — ListCycleEvents reads station_uid for the station and " +
			"would now return one nameless key for the whole site. Put `station` in the " +
			"argument after d.PayloadCode and station_uid in the column after payload_code")
	}
}
