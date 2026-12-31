package engine

import (
	"os"
	"strings"
	"testing"
)

// TestBinMove_IssuesTheRowAndTheHoldTogether pins that a bin move's creation and
// its soft hold on the bin are one transaction. CreateBinMove issues the move
// for its bin (dispatch.Need.Cart), and dispatch's issue writes the row (whose
// INSERT writes the creation history row), the take and the move's own
// reservation (holdCart), INSERT before hold, and commits them together, so a move that
// loses the bin writes nothing. A source read, because the fact is structural.
//
// Scar: the two doors once stamped creation and reserved the bin at opposite
// points, and reserve-then-stamp gave a move that lost the bin in between a
// failure with no beginning.
func TestBinMove_IssuesTheRowAndTheHoldTogether(t *testing.T) {
	t.Parallel()
	door := sourceFunc(t, "bin_move.go", "func (e *Engine) CreateBinMove(")
	if !strings.Contains(door, "IssueOrder(") || !strings.Contains(door, "Cart:") {
		t.Fatal("CreateBinMove no longer issues the move for its bin: the row and the bin's hold are no longer one transaction")
	}
	issue := sourceFunc(t, "../dispatch/builder.go", "func issue(")
	insert, hold := strings.Index(issue, "orders.Create(tx"), strings.Index(issue, "holdCart(tx")
	if insert < 0 || hold < 0 {
		t.Fatalf("the issue no longer calls orders.Create (%d) and holdCart (%d) on its transaction", insert, hold)
	}
	if !strings.Contains(sourceFunc(t, "../dispatch/builder.go", "func holdCart("), "reservations.Acquire(tx") {
		t.Fatal("holdCart no longer takes the bin's reservation on the issue's transaction")
	}
	if insert > hold {
		t.Error("the issue takes the bin before it writes the order: the reservation names an order id the INSERT has not made yet")
	}
}

// sourceFunc returns the text of the function whose declaration starts sig.
func sourceFunc(t *testing.T, path, sig string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := string(b)
	start := strings.Index(src, sig)
	if start < 0 {
		t.Fatalf("no %q in %s — did it move, or get renamed?", sig, path)
	}
	rest := src[start:]
	before, _, ok := strings.Cut(rest, "\n}\n")
	if !ok {
		t.Fatalf("could not find the end of %q in %s", sig, path)
	}
	return before
}
