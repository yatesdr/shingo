package dispatch

import (
	"encoding/json"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/orders"
)

// An order_bins row's pick_step and drop_step are positions in the order's
// plan, written by the complex hand (handFromComplexPlan, recordClaimedBins)
// against the plan at claim time; spliceCoreWaits then inserts a wait ahead of
// every gated lane entry, so every position at or after an insertion moves.
// A mutation that shifts positions owns every stored position it shifts, so
// the splice repairs the rows here rather than each reader compensating: a
// row left on its pre-splice index makes binForStep find no row, fall back to
// the bin at the machine, and the lane gate refuse entry for good.
// PIN: TestReindexCarts_LandsTheRowsOnTheSplicedPlan

// spliceStepShift maps each pre-splice step index to its post-splice index. It
// reads the answer off the spliced plan itself: the steps the splice inserted
// are exactly the WaitKindLane and WaitKindTurn waits (the plan it is given
// carries neither, withoutInsertedWaits), and every other step is the next
// original step in order, so the map describes the plan being persisted. Only
// entries that move are returned; an empty map means nothing shifted.
func spliceStepShift(spliced []resolvedStep) map[int]int {
	shift := make(map[int]int)
	pre := 0
	for post, s := range spliced {
		if s.Action == protocol.ActionWait && (s.WaitKind == WaitKindLane || s.WaitKind == WaitKindTurn) {
			continue // inserted by the splice; it has no pre-splice position
		}
		if post != pre {
			shift[pre] = post
		}
		pre++
	}
	return shift
}

// reindexCartsForSplice moves an order's rows onto the spliced plan's
// positions (moveCarts), then checks them against it. A failure is returned,
// not logged past: rows left on stale positions wedge the order at the gate
// and show nowhere else. PIN: TestReindexFailure_ParksTheDemandInsteadOfKillingIt
func (d *Dispatcher) reindexCartsForSplice(order *orders.Order, spliced []resolvedStep) error {
	n, err := moveCarts(d.db, order, spliceStepShift(spliced))
	if err != nil {
		return fmt.Errorf("reindex the carts of order %d: %w", order.ID, err)
	}
	if n == 0 {
		return nil
	}
	d.dbg("splice: order %d's carts re-indexed onto the spliced plan (%d position(s) moved)", order.ID, n)

	// Then it checks itself, live (cartsPlanMismatch), loudly rather than
	// fatally: a drifted row makes the lane gate refuse with a cause rather than
	// send a robot somewhere unsafe, so failing the order would kill demand over
	// Core's own bookkeeping, and a retry cannot fix a code fault.
	// PIN: TestCartsInvariant_RunsOnTheDispatchPath
	if vErr := cartsPlanMismatch(spliced, order.Carts); vErr != nil {
		log.Printf("INVARIANT: order %d's carts do not describe the plan it will run: %v "+
			"— the re-index ran and did not land the rows where they belong. The lane gate resolves "+
			"WHICH CART an entry wants from these rows, so this order's entry will be answered with "+
			"the wrong cart. It refuses rather than wedges, but the answer never changes. This is a "+
			"defect in the shift, not a plant condition, and it will not clear on a retry",
			order.ID, vErr)
	}
	return nil
}

// unspliceCarts is reindexCartsForSplice run backwards, for a writer about to
// store a plan without the waits the stored one carries: the shift that takes
// each row on a spliced position back to its step's position without them,
// for the writer's own plan write (planWrite.bins), so the rows and the plan
// move in one transaction. Read off the stored plan (spliceStepShift) and
// inverted. Nil when the stored plan carries no inserted wait, the plan being
// written keeps its own, or no row stands on a moved position. Its writers:
// persistWidenedPlan and the allocator's fungible slot revert
// (reserveComplexSlots).
func unspliceCarts(order *orders.Order, unspliced []resolvedStep) map[int]int {
	if len(spliceStepShift(unspliced)) != 0 {
		return nil
	}
	var stored []resolvedStep
	if err := json.Unmarshal([]byte(order.StepsJSON), &stored); err != nil {
		return nil // an unreadable stored plan names no positions to move from
	}
	back := map[int]int{}
	for pre, post := range spliceStepShift(stored) {
		back[post] = pre
	}
	return cartShift(order, back)
}

// moveCarts moves the order's rows with its plan after a transform moved plan
// positions: moved[old] = new. Only the positions a row names are written, in
// one write (ShiftOrderBinSteps), none when no row moves; order.Carts follows.
// Returns how many positions moved.
func moveCarts(db *store.DB, order *orders.Order, moved map[int]int) (int, error) {
	applicable := cartShift(order, moved)
	if len(applicable) == 0 {
		return 0, nil
	}
	if err := db.ShiftOrderBinSteps(order.ID, applicable); err != nil {
		return 0, err
	}
	shiftCarts(order, applicable)
	return len(applicable), nil
}

// cartShift is the part of moved (old position to new) that a cart of the
// order stands on; nil when none does.
func cartShift(order *orders.Order, moved map[int]int) map[int]int {
	var applicable map[int]int
	for _, c := range order.Carts {
		for _, at := range []*int{c.PickStep, c.DropStep} {
			if at == nil {
				continue
			}
			if to, ok := moved[*at]; ok {
				if applicable == nil {
					applicable = map[int]int{}
				}
				applicable[*at] = to
			}
		}
	}
	return applicable
}

// shiftCarts moves order.Carts' positions as the rows were moved (shift).
func shiftCarts(order *orders.Order, shift map[int]int) {
	if len(shift) == 0 {
		return
	}
	for i := range order.Carts {
		c := &order.Carts[i]
		c.PickStep, c.DropStep = shiftedStep(c.PickStep, shift), shiftedStep(c.DropStep, shift)
	}
}

// shiftedStep is at after the shift, a fresh pointer when it moved.
func shiftedStep(at *int, shift map[int]int) *int {
	if at == nil {
		return nil
	}
	if to, ok := shift[*at]; ok {
		return &to
	}
	return at
}

// cartsPlanMismatch checks that every row names steps of the plan that do what
// the row says: its pick step a pickup (or domain.InHand, a cart in hand when
// the plan starts), its drop step a dropoff after it. Returns the breach, or
// nil.
//
// It is the order_bins analog of assertEachWaitGatesItsEntry, and it exists for
// the same reason: a position that drifts still READS as valid, so the only way
// to catch it is to ask the plan whether the position means what the row says
// it means. After a splice, a row left on its old position names a WAIT or the
// wrong kind of step; an index alone is always "present".
func cartsPlanMismatch(steps []resolvedStep, carts []domain.Cart) error {
	for _, c := range carts {
		if c.PickStep == nil {
			continue // carried over from before the rows (v173): no steps to check
		}
		pick := *c.PickStep
		if pick != domain.InHand {
			if pick < 0 || pick >= len(steps) {
				return fmt.Errorf("the row for bin %d names pick step %d, but the plan has %d steps", c.BinID, pick, len(steps))
			}
			if steps[pick].Action != protocol.ActionPickup {
				return fmt.Errorf("the row for bin %d names step %d as its pickup, but step %d of the plan is %q at %q — "+
					"the rows describe a different plan than the one that will run", c.BinID, pick, pick, steps[pick].Action, steps[pick].Node)
			}
		}
		if c.DropStep == nil {
			continue
		}
		drop := *c.DropStep
		if drop <= pick || drop >= len(steps) {
			return fmt.Errorf("the row for bin %d names drop step %d after pick step %d, outside a plan of %d steps", c.BinID, drop, pick, len(steps))
		}
		if steps[drop].Action != protocol.ActionDropoff {
			return fmt.Errorf("the row for bin %d names step %d as its set-down, but step %d of the plan is %q at %q — "+
				"the rows describe a different plan than the one that will run", c.BinID, drop, drop, steps[drop].Action, steps[drop].Node)
		}
	}
	return nil
}
