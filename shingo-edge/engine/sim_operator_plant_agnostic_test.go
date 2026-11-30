//go:build sim

package engine

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestSimOperator_NamesNoPlantsNodes: sim_operator.go names no plant's nodes in
// a string literal. Everything the sim operator needs it derives: markets from
// the active claims' inbound and outbound, manual_swap nodes from the
// process-node table. A hardcoded plant name fails silently, degrading to a
// no-op that looks like a healthy sweep. The pattern is the house node-naming
// shape (a 3+ letter uppercase prefix, an underscore: SYN_MARKET, PLN_001), the
// shape every plant in this repo uses and the bug had; it is not a general
// node-name oracle.
//
// Scar: a hardcoded "SYN_MARKET" killed a two-and-a-half-hour soak on a plant
// with SYN_STAMP and SYN_COMP: the negative-bin sweep looked up a group that did
// not exist and returned on every tick, logging nothing, while six of twelve
// carriers stayed stranded.
func TestSimOperator_NamesNoPlantsNodes(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("sim_operator.go")
	testutil.MustNoErr(t, err, "read sim_operator.go")
	// Node-shaped identifiers inside double-quoted string literals only. A prose
	// comment may name SYN_MARKET all it likes — the tombstone above the deleted
	// constant does, and it should.
	literal := regexp.MustCompile(`"[^"]*"`)
	nodeish := regexp.MustCompile(`\b[A-Z]{3,}_[A-Z0-9]+\b`)

	var found []string
	for i, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		for _, lit := range literal.FindAllString(line, -1) {
			for _, hit := range nodeish.FindAllString(lit, -1) {
				found = append(found, hit+" (line "+itoaLocal(i+1)+")")
			}
		}
	}
	if len(found) > 0 {
		t.Errorf("sim_operator.go names plant nodes in string literals: %s\n"+
			"The sim operator runs against whatever plant is seeded, so a node name written down here "+
			"is a name that can disagree with the plant — and it fails SILENTLY when it does, because "+
			"every lookup degrades to an empty result that reads as 'nothing to do'. That is exactly "+
			"how negBinMarket=\"SYN_MARKET\" stranded half the carrier pool for a whole soak.\n"+
			"Derive it instead: markets from the active claims' InboundSource/OutboundDestination, "+
			"manual_swap nodes from ListProcessNodes.", strings.Join(found, ", "))
	}
}

// TestOperatorHasWorkAt pins the sweep's decision, both boundaries included. The
// two roles are exact opposites, so an inverted predicate fails silently: an
// operator that loads full bins and clears empty ones. The bin id separates "a
// carrier is here and empty" from "nothing is here"; a negative count is still a
// carrier waiting to be filled, which a `== 0` test would skip, and those are the
// bins the negative sweep exists to rescue.
//
// Scar: the predicate took only the UOP, so a loader window with nothing on it
// read as an empty carrier: four idle loaders were scheduled, each failed eight
// times with "no bin at node", every reconcile tick.
func TestOperatorHasWorkAt(t *testing.T) {
	t.Parallel()
	const someBin = int64(7)
	cases := []struct {
		name       string
		wantsEmpty bool
		binID      int64
		uop        int
		want       bool
	}{
		{"loader holding an empty carrier", true, someBin, 0, true},
		{"loader holding an over-consumed carrier", true, someBin, -2, true},
		{"loader holding a full bin", true, someBin, 40, false},
		{"unloader holding a full bin", false, someBin, 20, true},
		{"unloader holding a part-drained bin", false, someBin, 3, true},
		{"unloader holding an empty carrier", false, someBin, 0, false},
		{"unloader holding an over-consumed carrier", false, someBin, -1, false},
		// The rows the live run added.
		{"loader standing empty is NOT an empty carrier", true, 0, 0, false},
		{"unloader standing empty", false, 0, 0, false},
	}
	for _, c := range cases {
		// The sweep reads the bins table, whose row carries the count's crossing
		// (Stocked: above zero), never the count: each case's count as its row.
		if got := operatorHasWorkAt(c.wantsEmpty, c.binID, c.uop > 0); got != c.want {
			t.Errorf("%s: operatorHasWorkAt(%v, bin=%d, %d) = %v, want %v",
				c.name, c.wantsEmpty, c.binID, c.uop, got, c.want)
		}
	}
}

// itoaLocal keeps the tripwire free of an strconv import for one call.
func itoaLocal(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
