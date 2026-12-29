package engine

import (
	"fmt"
	"slices"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The arrival claim guard: every writer that moves a bin to an order's
// destination asks one question, may this order place this bin? An order
// whose bin was re-claimed and moved between the fleet's FINISHED and Core
// processing it would otherwise drag the bin's record to its own destination,
// teleporting a bin that is physically elsewhere. Every refusal is counted
// and logged at a level that is always on (recordArrivalRefusal); the
// delivery writer then fails the order loudly instead of reporting it
// delivered.
// PIN: TestArrivalGuard_OneSpelling
// PIN: TestDeliveredWithForeignCargo_FailsLoud

// ArrivalRefusal is a refused placement: the order tried to move a bin it does
// not own. Site names the writer that refused, so a count reads back to a path
// without grepping. It carries the bin's position and the intended destination
// as well as the claim, so the log line can be diagnosed afterwards: there is
// no bin position history.
type ArrivalRefusal struct {
	OrderID   int64
	BinID     int64
	ClaimedBy *int64
	Site      string
	// AtNodeID is where the bin actually sits; DestNodeID where this order meant
	// to put it. Zero means unknown/unset rather than node 0.
	AtNodeID   int64
	DestNodeID int64
}

// Reason renders the refusal for an operator-facing line or a cause string.
func (r *ArrivalRefusal) Reason() string {
	claimed := "nobody"
	if r.ClaimedBy != nil {
		claimed = fmt.Sprintf("order %d", *r.ClaimedBy)
	}
	return fmt.Sprintf("bin %d is claimed by %s, not by order %d", r.BinID, claimed, r.OrderID)
}

// Context is the diagnosable half: where the bin is versus where it was owed.
func (r *ArrivalRefusal) Context() string {
	at := "unknown"
	if r.AtNodeID != 0 {
		at = fmt.Sprintf("node %d", r.AtNodeID)
	}
	dest := "unknown"
	if r.DestNodeID != 0 {
		dest = fmt.Sprintf("node %d", r.DestNodeID)
	}
	return fmt.Sprintf("bin is at %s, this order's destination was %s", at, dest)
}

// refuseArrival is THE predicate. nil means the placement may proceed.
//
// COMPOUND CHILDREN ARE EXEMPT, and that is not a loophole: one multi-step plan
// touching a bin in several legs claims it for the LAST leg only, so an interim
// child legitimately moves a bin its sibling holds. The leg's sibling-scoped
// claim (store.ClaimCompoundLegBinTx) is what makes this safe — a bin claimed
// from OUTSIDE the compound refuses the dig at birth and the leg at its
// handover, so a child reaching here cannot be carrying an unrelated order's
// bin.
func refuseArrival(order *orders.Order, bin *bins.Bin, destNodeID int64, site string) *ArrivalRefusal {
	if order == nil || bin == nil {
		return nil
	}
	if order.ParentOrderID != nil {
		return nil
	}
	if bin.ClaimedBy != nil && *bin.ClaimedBy == order.ID {
		return nil
	}
	at := int64(0)
	if bin.NodeID != nil {
		at = *bin.NodeID
	}
	return &ArrivalRefusal{
		OrderID: order.ID, BinID: bin.ID, ClaimedBy: bin.ClaimedBy, Site: site,
		AtNodeID: at, DestNodeID: destNodeID,
	}
}

// binAlreadyAt answers "is there anything left to place?", spelled once for
// both settle sites. It is not the whole of either decision: reapplyRefused
// wraps it in a terminal cut, and the delivery-time loop asks it for a reason
// of its own (applyMultiBinArrivalForOrder). Both ask it before the ownership
// question, because a bin that already landed is a finished delivery whoever
// holds the claim by now. A nil node_id (at _TRANSIT, or unplaced) is not
// "already there".
// PIN: TestBinAlreadyAt
func binAlreadyAt(bin *bins.Bin, destNodeID int64) bool {
	return bin != nil && bin.NodeID != nil && *bin.NodeID == destNodeID
}

// reapplyRefused is the completion-time question, which is not refuseArrival's
// though the two share an ownership test: a delivery-time writer is about to
// place, so any mismatch is a refusal, while the completion safety net asks
// whether anything is left to re-apply. It asks, in order: is the order ended
// (orderIsTerminal: skip, its bin may have moved on to a successor); has the
// bin landed at destNodeID (skip, a delivery that worked); and only then, not
// landed, is the claim another's (refuseArrival, whose compound-child
// exemption applies). The order lives in here, not at the two call sites.
// PIN: TestReapplyRefused_ArrivedCheckComesFirst
// PIN: TestReapplyRefused_TerminalOrderHasNoSafetyNetWork
func reapplyRefused(order *orders.Order, bin *bins.Bin, destNodeID int64, site string) (skip bool, refusal *ArrivalRefusal) {
	if order == nil || bin == nil {
		return false, nil
	}
	// A terminal order's net has no work: the completion handler fires on
	// (X → delivered), which is not terminal and is the firing the net exists
	// for, and again on (delivered → confirmed), by when the bin has often moved
	// on to a successor. Skipped per bin, not at the call sites, so the net
	// still settles the order's other carts.
	if orderIsTerminal(order) {
		return true, nil
	}
	if binAlreadyAt(bin, destNodeID) {
		// It landed: nothing to re-apply or report, whoever holds the claim.
		return true, nil
	}
	if r := refuseArrival(order, bin, destNodeID, site); r != nil {
		return true, r
	}
	return false, nil // still ours and not yet landed — re-apply, that is the net's job
}

// takenSinceItsLanding reports a cart this order landed in a lane at its
// dropoff block (landFinalInLane) and another order has moved since: placing it
// now would drag the record back to a slot the cart has left. The order's
// occupancy row tells it from a cart that never landed: the release keeps the
// row while the cart is unrecorded (Dispatcher.ReleaseLaneOccupancy), so with
// the row gone it did land, and with the row there refuseArrival answers. No
// statement for a cart at its drop or still claimed by the order; an unreadable
// lane answers false.
// PIN: TestStoreBlock_ACartTakenAfterItsLandingIsNotDraggedBack
func (e *Engine) takenSinceItsLanding(order *orders.Order, bin *bins.Bin, dest *nodes.Node) bool {
	if order == nil || bin == nil || dest == nil || binAlreadyAt(bin, dest.ID) ||
		(bin.ClaimedBy != nil && *bin.ClaimedBy == order.ID) {
		return false
	}
	lane, err := e.db.LaneOf(dest)
	if err != nil || lane == nil {
		return false
	}
	inside, err := reservations.OccupantsOf(e.db.DB, lane.ID)
	if err != nil {
		e.logFn("engine: order %d bin %d: who is in lane %s: %v", order.ID, bin.ID, lane.Name, err)
		return false
	}
	return !slices.Contains(inside, order.ID)
}

// The sites, named once so the tally's keys cannot drift from the call sites.
const (
	arrivalSiteDelivery      = "delivery"
	arrivalSiteCompletionNet = "completion safety-net"
)

// arrivalRefusalTally counts refusals per site for the run; it should read
// zero. In-process and reset on restart on purpose: it is a tripwire reading,
// not a fact anything recovers from, and the log line is the durable evidence.
var arrivalRefusalTally = struct {
	mu     lockcheck.Mutex[lockorder.ArrivalTally]
	bySite map[string]int
}{bySite: map[string]int{}}

// nil is "nothing was refused" and must stay cheap to pass in — callers hand it
// the predicate's result directly. A tripwire that panics the engine it watches
// is worse than the state it exists to catch.
func noteArrivalRefusal(r *ArrivalRefusal) {
	if r == nil {
		return
	}
	arrivalRefusalTally.mu.Lock()
	defer arrivalRefusalTally.mu.Unlock()
	arrivalRefusalTally.bySite[r.Site]++
}

// ArrivalRefusalTally returns refusals-so-far by site. Expected to be EMPTY: a
// refusal means two orders were pointed at one bin, which the claim lifecycle is
// supposed to make impossible.
func ArrivalRefusalTally() map[string]int {
	arrivalRefusalTally.mu.Lock()
	defer arrivalRefusalTally.mu.Unlock()
	out := make(map[string]int, len(arrivalRefusalTally.bySite))
	for k, v := range arrivalRefusalTally.bySite {
		out[k] = v
	}
	return out
}

// resetArrivalRefusalTally exists for tests, which must not inherit a count from
// whichever test ran before them.
func resetArrivalRefusalTally() {
	arrivalRefusalTally.mu.Lock()
	defer arrivalRefusalTally.mu.Unlock()
	arrivalRefusalTally.bySite = map[string]int{}
}

// ArrivalRefusalMarker is the per-event line's search string, named once so the
// emitter, the periodic tally and the guard test share it. The tally line must
// not contain it: a should-be-zero that quotes its own grep pattern is counted
// by that grep, and reads non-zero forever.
const ArrivalRefusalMarker = "arrival refused at"

// recordArrivalRefusal is what every call site uses: count it, and say it at a
// level that is always on. Returns the refusal so the caller can propagate it.
func (e *Engine) recordArrivalRefusal(r *ArrivalRefusal) *ArrivalRefusal {
	if r == nil {
		return nil
	}
	noteArrivalRefusal(r)
	e.logFn("WARN: "+ArrivalRefusalMarker+" %s — %s (%s). The order will not place it. Expected count "+
		"is ZERO: the bin did not reach this order's destination AND this order does not own it, so "+
		"two orders were pointed at one bin.",
		r.Site, r.Reason(), r.Context())
	return r
}
