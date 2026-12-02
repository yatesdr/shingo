package main

import (
	"strings"
	"testing"

	"shingo/protocol"
)

// TestStallPopulationsPartitionTheNonTerminalStatuses: every non-terminal
// status, on each side of the ask, lands in exactly one stall kind. That makes
// "nothing is stalled" a statement about the whole plant rather than about
// the statuses somebody remembered, and a status added to protocol fails this
// test until a kind claims it.
//
// Scar: the kinds were written as SQL by hand (`status='staged'`,
// `status='queued'`, and not terminal and not queued, staged, pending or
// sourcing), each defensible alone, and read together `pending` and
// `sourcing` matched none: orders waiting in them were watched by nothing.
func TestStallPopulationsPartitionTheNonTerminalStatuses(t *testing.T) {
	t.Parallel()
	for _, s := range protocol.AllStatuses() {
		if protocol.IsTerminal(s) {
			continue
		}
		for _, asking := range []bool{false, true} {
			var claimed []string
			for _, p := range stallPopulations {
				if p.match(s, asking) {
					claimed = append(claimed, p.label)
				}
			}
			switch len(claimed) {
			case 1:
				// exactly one kind owns it
			case 0:
				t.Errorf("status %q (asking %v) is non-terminal and belongs to NO stall population — an order "+
					"sitting in it forever is invisible to the checker. This is how `pending` and "+
					"`sourcing` went unwatched: every clause was written separately and none of them "+
					"covered the gap between them", s, asking)
			default:
				t.Errorf("status %q (asking %v) belongs to %d stall populations (%s) — it would be reported twice, "+
					"under two different thresholds, and the shorter one would always win",
					s, asking, len(claimed), strings.Join(claimed, ", "))
			}
		}
	}
}

// TestStallPopulationsExcludeTerminalStatuses is the other half. A terminal order
// has stopped making progress BY DEFINITION; flagging one as stalled would bury
// every real finding under the plant's whole history.
func TestStallPopulationsExcludeTerminalStatuses(t *testing.T) {
	t.Parallel()
	for _, s := range protocol.AllStatuses() {
		if !protocol.IsTerminal(s) {
			continue
		}
		for _, p := range stallPopulations {
			for _, asking := range []bool{false, true} {
				if p.match(s, asking) {
					t.Errorf("terminal status %q (asking %v) is claimed by the %q stall population — every "+
						"confirmed order in the run would be reported as stalled", s, asking, p.label)
				}
			}
		}
	}
}

// TestStallPopulationClausesAreRealSQL pins the rendering, not just the
// predicates: a population is only as good as the query it becomes. The empty
// case is the one worth asserting: `status IN ()` is a Postgres syntax error,
// so a kind whose predicate matched nothing would fail its query every run,
// and checkStalledOrders would print FAILED TO RUN for it in place of its
// stalls.
func TestStallPopulationClausesAreRealSQL(t *testing.T) {
	t.Parallel()
	for _, p := range stallPopulations {
		c := p.clause()
		if strings.Contains(c, "IN ()") {
			t.Errorf("%q renders %q — an empty IN list is a syntax error, and the caller skips a "+
				"failed query without saying so", p.label, c)
		}
		if c == "FALSE" {
			t.Errorf("%q matches no status at all, so the kind is dead and its threshold is "+
				"never applied to anything", p.label)
		}
	}
}
