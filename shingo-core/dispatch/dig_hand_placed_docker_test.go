//go:build docker

package dispatch

import (
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// dig_hand_placed_docker_test.go — what happens to a person's order when a dig
// that outranks it takes the bin they named. Clearing the holder's bin_id is a
// recalculation for an ordinary demand, but for a hand-placed one it re-aims
// somebody's instruction at whatever bin stands at that node next; so the
// hand-placed order fails, out loud, under a code of its own.

// TestDigTakesAHandPlacedBin_FailsLoudlyWithItsOwnCode pins that disposition.
//
// MUTATION: drop the failDisplacedForCart call: the bin move sits queued, pointing
// at a bin the dig owns and holding no reservation on it, invisible and permanent.
func TestDigTakesAHandPlacedBin_FailsLoudlyWithItsOwnCode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	blocker := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-HAND-BLOCKER")
	_ = createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-HAND-TARGET")

	// A person at a Core door: a bin move naming THIS bin, holding it softly,
	// stamped the way the door stamps it.
	byHand := &orders.Order{
		EdgeUUID: "uuid-hand-placed-move", StationUID: "line-1",
		OrderType: OrderTypeMove, Status: StatusPending, Quantity: 1,
		SourceNode:   slots[0].Name,
		NamedBinID:   &blocker.ID,
		OriginClass:  protocol.OriginClassNoDemand,
		SourceIntent: SourceIntentForType(OrderTypeMove),
	}
	byHand.HoldFromBirth(blocker.ID)
	testutil.MustNoErr(t, db.CreateOrder(byHand), "create hand-placed move")
	testutil.MustNoErr(t, reservations.Acquire(db.DB, byHand.ID, byHand.ID, blocker.ID, "test"), "reserve blocker")

	// The dig outranks, a stated precondition: the hand-placed move, seeded
	// first and so older at equal priority, would keep its bin. Whether a dig
	// can take it is the ranked take's (ranked_take_docker_test.go).
	parent := &orders.Order{
		EdgeUUID: "uuid-hand-placed-dig", StationUID: "line-1",
		OrderType: OrderTypeComplex, Status: StatusReshuffling,
		Priority: 1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create dig parent")

	plan, err := PlanLaneMouthClear(db, slots[1], lane, grp.ID, reservations.Anyone)
	testutil.MustNoErr(t, err, "plan unbury")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	testutil.MustNoErr(t, d.writeCompoundChildren(parent, plan, nil), "writeCompoundChildren")

	after, err := db.GetOrder(byHand.ID)
	testutil.MustNoErr(t, err, "reload hand-placed order")

	if !protocol.IsTerminal(after.Status) {
		t.Fatalf("hand-placed order is %q, want a terminal — it points at a bin the dig now owns "+
			"and holds no reservation on it, and nothing in the tree re-acquires. Left live it is "+
			"queued forever with claim-failed and no releaser", after.Status)
	}
	if strings.Contains(strings.ToLower(after.ErrorDetail), "payload_code") {
		t.Errorf("failed with %q — that is the structural arm, which is a sentence about a "+
			"construction bug. A move door does not set a payload code and is not supposed to",
			after.ErrorDetail)
	}
	if !strings.Contains(after.ErrorDetail, "dig") {
		t.Errorf("error detail = %q; it must say a dig took the bin, and where it went — the "+
			"person who asked for this move is the reader", after.ErrorDetail)
	}

	code := terminalCodeFor(t, db, byHand.ID)
	if code != string(protocol.TermBinDugAway) {
		t.Errorf("terminal code = %q, want %q — not claim_failed (nothing raced) and not "+
			"structural (nothing is malformed)", code, protocol.TermBinDugAway)
	}
}

// terminalCodeFor reads the code off the order's terminal history row.
func terminalCodeFor(t *testing.T, db interface {
	ListOrderHistory(int64) ([]*orders.History, error)
}, orderID int64) string {
	t.Helper()
	rows, err := db.ListOrderHistory(orderID)
	testutil.MustNoErr(t, err, "read order history")
	for _, row := range slices.Backward(rows) {
		if protocol.IsTerminal(row.Status) {
			return row.Code
		}
	}
	t.Fatalf("order %d has no terminal history row", orderID)
	return ""
}
