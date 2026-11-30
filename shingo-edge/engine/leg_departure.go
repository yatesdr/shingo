package engine

import (
	"strings"
	"time"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// Leg departure: a live leg stops being its cell's business when two facts
// hold. (a) The fleet has confirmed the last step of its steps_json whose node
// is in the cell set (cellSetFor), stamped cell_left_at; (b) its own placement
// at the line position is recorded (the runtime shows a bin). single_robot
// leaves the cell's nodes one step after it places, so (a) alone would admit a
// second supply while the filled position still reads empty. Departure is read
// from the steps, never from claim.SwapMode: a new swap mode inherits it, or
// fails the walkers. The proof events and the readers are on
// docs/order-lifecycle.md, "Departed legs and cell-done".
// PIN: TestEverySwapLegDepartsProvablyAndConfirmsOnPlacement, TestOnlySingleRobotDepartsWhileItStillOwesAPlacement

const (
	// departureKindPickup: the last cell step is a pickup that is not the leg's
	// final step. BinPickedUp at that location is the proof.
	departureKindPickup = "pickup"
	// departureKindFinal: the last cell step IS the final step, so the leg
	// cannot leave the cell before it is done. Terminal is the proof.
	departureKindFinal = "final"
)

// cellSetFor returns the node names that belong to this claim's cell.
//
// The empty string is not a member: an unconfigured OutboundStaging would
// otherwise match every step whose Node is blank (buildStep emits that for a
// deferred dedicated-loader dropoff) and read the whole market as cell.
// PIN: TestBinPickedUp_ThePlantsLineThroughItsHome
func cellSetFor(claim *processes.NodeClaim) map[string]bool {
	cell := map[string]bool{}
	if claim == nil {
		return cell
	}
	// The claim's own geometry, plus its two staging nodes — which are part of
	// the cell for departure purposes but are not positions the cell occupies,
	// so they are added here rather than folded into Positions.
	for _, n := range claim.Positions() {
		cell[n] = true
	}
	for _, n := range []string{claim.InboundStaging, claim.OutboundStaging} {
		if n != "" {
			cell[n] = true
		}
	}
	return cell
}

// lastCellStep returns the index of the last step whose node is in the cell set.
// ok=false means the leg never touches the cell — it departed trivially.
func lastCellStep(steps []protocol.ComplexOrderStep, cell map[string]bool) (int, bool) {
	idx, found := -1, false
	for i, s := range steps {
		if s.Node != "" && cell[s.Node] {
			idx, found = i, true
		}
	}
	return idx, found
}

// legDepartsAt reports HOW this leg leaves the cell, and at which node.
//
// ok=false when the leg never touches the cell, or its last cell step is a
// dropoff (or a wait) followed by off-cell steps, which neither proof event can
// speak about. That fails closed: the leg stays undeparted and holds the cell
// until terminal.
// PIN: TestBinPickedUp_UnprovableShapeSaysSo
func legDepartsAt(steps []protocol.ComplexOrderStep, cell map[string]bool) (kind string, node string, ok bool) {
	idx, found := lastCellStep(steps, cell)
	if !found {
		return "", "", false
	}
	last := steps[idx]
	if idx == len(steps)-1 {
		return departureKindFinal, last.Node, true
	}
	if last.Action == protocol.ActionPickup {
		return departureKindPickup, last.Node, true
	}
	return "", "", false
}

// orderWorksTheCell reports whether o is live and not departed: the one answer
// to "is this cell busy" that every admission reader asks, so they cannot
// disagree (the readers are listed on docs/order-lifecycle.md, "Departed legs
// and cell-done"). Not departed is the fail-closed default: a row from before
// departed_at existed, a leg whose last cell step is its own final step, and a
// leg whose shape could not be proved all read as still working the cell.
// PIN: TestDepartedLegAdmitsTheNextSwap_AllThreeGuardsAgree
func orderWorksTheCell(o *domain.Order) bool {
	if o == nil {
		return false
	}
	return !orders.IsTerminal(o.Status) && !o.Departed
}

// rePullOnEmptyOutPickup is the re-pull gate for an auto_push unloader when its
// empty-out (U2) lifts the carrier: the next full is pulled while the U2
// travels, not after it lands, because Core moves the carrier to _TRANSIT
// before it sends BinPickedUp (shingo-core
// TestU2Pickup_WindowReadsEmptyBeforeTheLanding). It fires for a move tracked
// at, sourced from and lifted at a consume loader window whose claim
// (claimAtNode: the Core loader's synthesized one, else the stored one) has
// AutoPush. Edge-local reads until it fires, then one ask, not waited for
// (rePushOwnUnloader).
// PIN: TestAutoPushCycle_SingleWindow_RefillsAtThePickup
func (e *Engine) rePullOnEmptyOutPickup(order *domain.Order, location string) {
	if order == nil || order.ProcessNodeID == nil || order.OrderType != orders.TypeMove {
		return
	}
	node, err := e.db.GetProcessNode(*order.ProcessNodeID)
	if err != nil || node == nil {
		return
	}
	here := strings.TrimSpace(node.CoreNodeName)
	if here == "" || strings.TrimSpace(location) != here || strings.TrimSpace(order.SourceNode) != here {
		return
	}
	claim := e.claimAtNode(node)
	if claim == nil || !claim.IsLoaderNode() || claim.Role != protocol.ClaimRoleConsume || !claim.AutoPush {
		return
	}
	e.rePushOwnUnloader(node)
}

// stampDepartureIfLeftCell stamps cell_left_at when the pickup Core reported is
// the last cell step of the leg's own steps, and completes the departure if the
// leg's placement is already recorded; settleCellPlacement completes it
// otherwise. It is order work, not seat work (HandleBinPickedUp): single_robot
// departs at OutboundStaging, and a press's cell pickups can be front or back.
// Every early exit is silent, and a failed read leaves the leg undeparted: a
// wrong "departed" admits a second swap into a cell a robot is standing in.
// PIN: TestBinPickedUp_StampsOnTheProofStepAndNoEarlierOne, TestBinPickedUp_HoldsTheCellUntilThePlacementIsRecorded
func (e *Engine) stampDepartureIfLeftCell(order *domain.Order, location string) {
	if order == nil || order.ProcessNodeID == nil {
		return
	}
	node, err := e.db.GetProcessNode(*order.ProcessNodeID)
	if err != nil || node == nil {
		return
	}
	// claimAtNode, not runtime.ActiveClaimID: the runtime pointer is the swap
	// machinery's and is nil for long stretches of a cell's life; the claim
	// describes the cell's geometry, the only thing wanted here.
	claim := e.claimAtNode(node)
	if claim == nil {
		return
	}
	cell := cellSetFor(claim)
	stepsJSON, serr := e.db.GetOrderStepsJSON(order.ID)
	if serr != nil {
		return
	}
	steps, derr := decodeSteps(stepsJSON)
	if derr != nil {
		// A simple order stores no steps, and no swap leg is simple.
		return
	}
	if _, touches := lastCellStep(steps, cell); !touches {
		return
	}
	kind, departNode, ok := legDepartsAt(steps, cell)
	if !ok {
		// The tripwire: no builder should emit a shape the proof events cannot
		// speak about (TestEverySwapLegDepartsProvablyAndConfirmsOnPlacement).
		// The line names why a cell sits shut on a long swap.
		e.logFn("bin_picked_up: order %d (%s) — departure unprovable from its steps; the cell stays "+
			"shut until it goes terminal", order.ID, order.UUID)
		return
	}
	if kind != departureKindPickup {
		return
	}
	if strings.TrimSpace(departNode) != strings.TrimSpace(location) {
		return
	}
	// Fact (a): the robot has left the cell's nodes. Stamped unconditionally —
	// it is a physical event and it is true whatever the placement record says.
	leftChanged, lerr := e.db.MarkOrderLeftCell(order.ID, time.Now().UTC())
	if lerr != nil {
		e.logFn("bin_picked_up: order %d — stamp cell-left at %s: %v", order.ID, departNode, lerr)
		return
	}

	// Fact (b). A leg that still owes this cell a placement nobody has recorded
	// is not departed — it has put a carrier on the line and cannot prove it.
	// settleCellPlacement finishes the departure when the bind lands.
	if e.cellPlacementOutstanding(node, claim, steps) {
		if leftChanged {
			e.logFn("bin_picked_up: order %d (%s) left the cell at %s but its own placement at %s is not "+
				"recorded — the cell stays shut until it lands", order.ID, order.UUID, departNode, claim.CoreNodeName)
		}
		return
	}
	e.markDeparted(order, departNode)
}

// cellPlacementOutstanding reports whether this leg owes the cell a placement
// nobody has recorded: it leaves a bin on claim.CoreNodeName
// (protocol.PlacesBinAt, the predicate confirmPolicy asks) and the cell's
// runtime shows no bin. The leg's own press pickup clears that pointer and its
// intermediate dropoff's landing sets it again. The witness is node-scoped,
// which is unambiguous because exactly one leg per cycle places at the line.
// An unreadable runtime answers "outstanding": a wrong "departed" admits a
// second delivery into a position a robot is about to fill.
// PIN: TestEverySwapLegDepartsProvablyAndConfirmsOnPlacement, TestSingleRobotWindow_StaysRefusedAt8WithoutThePlacement
func (e *Engine) cellPlacementOutstanding(node *processes.Node, claim *processes.NodeClaim, steps []protocol.ComplexOrderStep) bool {
	if node == nil || claim == nil {
		return false
	}
	if !protocol.PlacesBinAt(steps, claim.CoreNodeName) {
		return false
	}
	runtime, err := e.db.GetProcessNodeRuntime(node.ID)
	if err != nil || runtime == nil {
		return true
	}
	return runtime.ActiveBinID == nil
}

// markDeparted writes the departure stamp and logs it once: both triggers
// (stampDepartureIfLeftCell, settleCellPlacement) complete a departure here.
func (e *Engine) markDeparted(order *domain.Order, departNode string) {
	changed, merr := e.db.MarkOrderDeparted(order.ID, time.Now().UTC())
	if merr != nil {
		e.logFn("bin_picked_up: order %d — stamp departure at %s: %v", order.ID, departNode, merr)
		return
	}
	if !changed {
		// A replayed BinPickedUp: Core's poller holds block states in memory, so
		// a restart re-fires every already-FINISHED block once. One stamp, one log.
		return
	}
	e.logFn("bin_picked_up: order %d (%s) DEPARTED the cell at %s — it is carrying a bin away and no "+
		"longer blocks the next swap", order.ID, order.UUID, departNode)
}

// settleCellPlacement is the departure's second trigger: the placement record
// landing after the robot has left. The landing verb (landCarrier), the one
// Edge site that binds a carrier Core placed onto a cell, calls it; it
// completes the departure of every live leg at the node that has left the
// cell's nodes and was held back only by its unrecorded placement, so
// whichever fact arrives second finishes it. A read failure is silent and
// leaves the leg undeparted, holding its cell until terminal.
// PIN: TestBinPickedUp_HoldsTheCellUntilThePlacementIsRecorded
func (e *Engine) settleCellPlacement(nodeID int64) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		return
	}
	claim := e.claimAtNode(node)
	if claim == nil {
		return
	}
	rows, err := e.db.ListActiveOrdersByProcessNode(nodeID)
	if err != nil {
		return
	}
	cell := cellSetFor(claim)
	for i := range rows {
		order := &rows[i]
		if order.CellLeftAt == nil || order.Departed {
			continue
		}
		stepsJSON, serr := e.db.GetOrderStepsJSON(order.ID)
		if serr != nil {
			continue
		}
		steps, derr := decodeSteps(stepsJSON)
		if derr != nil {
			continue
		}
		if e.cellPlacementOutstanding(node, claim, steps) {
			continue
		}
		_, departNode, ok := legDepartsAt(steps, cell)
		if !ok {
			continue
		}
		e.markDeparted(order, departNode)
	}
}
