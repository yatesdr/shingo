package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/fleet"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// The gated-lane valve, one shape for every lane-bound order: it ships
// unsealed, ending at the lane's wait point, and its tail is appended when the
// lane is safe:
//
//	[pickup@source, wait@laneGatePoint]      Complete:false   (unsealed)
//	[dropoff@slot]                            complete:true    (seals it)
//
// When the lane is already safe the tail goes back to back with the create,
// so the robot does not dwell. There is no bypass class: two dispatch shapes
// would drift. The waybill, the durable state (the order row's status,
// vendor_order_id, wait_index, steps_json) and the append are the complex
// staging machinery's (docs/lanes.md, "The gate — where an order waits").

// PropLaneGatePoint is the node-property key, read on the LANE node, naming the
// RDS map point where a robot dwells while Core decides whether it may enter.
//
// It is a PROPERTY, not a Core node, on purpose. A Core node would join the node
// graph — dropoff-capacity accounting, lane child listings, the shuffle-slot pool
// — for a point that never holds a bin and is not part of the lane's geometry.
// The value is passed through to the fleet as a block location verbatim and is
// never resolved against nodes; only the fleet has to know it exists.
const PropLaneGatePoint = nodes.PropLaneGatePoint

// PropGroupWaitPoints is the node-property key, read on the NODE GROUP, naming
// the map points where robots with work anywhere in that group stand while Core
// decides which of its lanes they may enter. Comma-separated; blanks dropped. A
// robot at a waiting spot owns nothing, so the spot belongs to the group, which
// lets the release re-ask the whole group; sharing spots between groups is
// refused (a spot is near one block of lanes). A property, not Core nodes, as
// PropLaneGatePoint is. N points is not a capacity model: Core allocates none
// and counts nobody standing at one; the fleet queues the rest.
const PropGroupWaitPoints = nodes.PropGroupWaitPoints

// ParseWaitPoints splits a group's configured wait points, dropping blanks and
// surrounding space. Exported so the seeder and the UI validate what they are
// about to write with the SAME parse the dispatcher will read it back with — a
// door that accepts a value the reader then drops is a door that reports success
// for a lane that comes up ungated.
func ParseWaitPoints(raw string) []string { return nodes.ParseWaitPoints(raw) }

// laneGateTarget describes a destination that the valve owns: the lane node, the
// points its robots may stage at, and — once the splicer has chosen — the one it
// picked.
type laneGateTarget struct {
	lane *nodes.Node
	// gatePoint is the CHOSEN point. The splicer fills it via pointFor; the dig
	// dwell sets it directly, because a dwell slot is a specific place rather
	// than one of a group's spots.
	gatePoint string
	// points are the candidates gatePoint is chosen from, group order preserved.
	points []string
	// legacy records that these came from the LANE's own lane_gate_point rather
	// than its group's list. Reported, not acted on: the key keeps working for
	// one green cycle and is then deleted.
	legacy bool
}

// pointFor picks this target's wait point for one order: order.ID %
// len(points), deterministic so two runs of one seed stage the same robots at
// the same marks and their throughput compares. It is not load balancing:
// Core does not know how many robots stand where, and consulting occupancy
// here would make Core allocate floor traffic.
func (t laneGateTarget) pointFor(orderID int64) string {
	if len(t.points) == 0 {
		return t.gatePoint // a dwell slot, set directly
	}
	if orderID <= 0 {
		return t.points[0]
	}
	return t.points[int(orderID%int64(len(t.points)))]
}

// gateTargetForLane reports whether this lane is gated, and if so returns it
// with its candidate wait points: a lane is gated iff it has somewhere for its
// robots to stand (laneWaitPoints: its own legacy lane_gate_point, else its
// group's PropGroupWaitPoints). ok=false for a lane with no group or no point;
// the store refuses a lane whose group has none, and spliceLaneWait refuses a
// gated entry it meets without one. It takes the lane, which the splice holds.
func (d *Dispatcher) gateTargetForLane(lane *nodes.Node) (laneGateTarget, bool, error) {
	if lane == nil || lane.ParentID == nil {
		return laneGateTarget{}, false, nil
	}
	// The mark is the whole answer: a lane is gated iff there is somewhere for its
	// robots to stand. The lane's own key is a logged legacy override.
	points, legacy := d.laneWaitPoints(lane)
	if len(points) == 0 {
		return laneGateTarget{}, false, nil
	}
	if legacy {
		d.dbg("lane gate: %s is gated by its OWN lane_gate_point (%s) rather than its group's wait "+
			"points — legacy, and the key is scheduled for deletion; move the point to the group",
			lane.Name, points[0])
	}
	// gatePoint is pre-filled with the first candidate so a target is never
	// half-built: every reader that just wants "where does this lane's robot
	// stand" gets an answer, and the splicer overwrites it with the per-order
	// pick. A struct whose meaning depends on whether somebody has called
	// pointFor yet is a struct that will be read before somebody has.
	return laneGateTarget{lane: lane, gatePoint: points[0], points: points, legacy: legacy}, true, nil
}

// spliceLaneWait is the transform: it inserts a Core-owned wait immediately
// before each step that enters a gated lane, in whatever plan the order has, so
// everything before the wait is dispatched now. It splices only where steps
// are concrete (a blank node before an entry is an error); it puts a wait per
// gated lane the plan enters, each released by its own lane, a second touch of
// the same lane in a row being one wait; the step after each wait must be the
// entry it gates (asserted). A station wait under its lift is the entry, so
// the gate goes in front of it. ok=false when no gated lane is on the path.
// orderID picks the wait point; from is where the walk starts (spliceFrom).
// PIN: TestDispatcher_ComplexOrder_AWaitInALaneIsGatedAsItsEntry
func (d *Dispatcher) spliceLaneWait(r nodeReads, steps []resolvedStep, orderID int64, from spliceFrom) ([]resolvedStep, laneGateTarget, bool, error) {
	// gate is one inserted wait: where it goes, and which lane it guards.
	type gate struct {
		idx    int
		target laneGateTarget
	}
	var (
		gates   []gate
		blankAt = -1
		// inside is the gated lane the robot is currently in, as the walk sees it.
		// 0 means "not in a gated lane", which is both a create's start state and
		// what a step somewhere else resets it to.
		inside = from.inside
	)
	for i := from.at; i < len(steps); i++ {
		s := steps[i]
		if s.Action != protocol.ActionPickup && s.Action != protocol.ActionDropoff && !waitsUnderItsLift(steps, i) {
			continue
		}
		if s.Node == "" {
			if blankAt < 0 {
				blankAt = i
			}
			continue
		}
		node, err := r.GetNodeByDotName(s.Node)
		if err != nil || node == nil {
			inside = 0 // somewhere we cannot classify is somewhere else
			continue   // not a Core node we can classify; the claim path surfaces it
		}
		lane, err := r.LaneOf(node)
		if err != nil {
			return nil, laneGateTarget{}, false, fmt.Errorf("splice: resolve lane for %q: %w", s.Node, err)
		}
		if lane == nil {
			inside = 0
			continue
		}
		t, gated, err := d.gateTargetForLane(lane)
		if err != nil {
			return nil, laneGateTarget{}, false, err
		}
		if !gated {
			// UNREACHABLE: a lane is never without a mark. The store refuses a lane
			// whose group has no wait points and refuses unmarking a group with
			// lanes, and boot refuses a database that has one (nodes.UnmarkedLanes).
			// Reaching here means that rule was bypassed, and no robot is sent into
			// a lane the oracle cannot gate.
			return nil, laneGateTarget{}, false, fmt.Errorf("splice: %w: %s", nodes.ErrLaneUnmarked, lane.Name)
		}
		if lane.ID == inside {
			continue // still in the lane the last wait let it into
		}
		gates = append(gates, gate{idx: i, target: t})
		inside = lane.ID
	}
	if len(gates) == 0 {
		return steps, laneGateTarget{}, false, nil // nothing gated on this path
	}
	// Rule 1, against the last gate: a blank pickup or dropoff ahead of a gated
	// entry makes the plan's lane order undecidable. A dwelling dig leg has no
	// blank: its tail is absent and appended after the wait, and digDwellPlan
	// authors two concrete steps.
	if last := gates[len(gates)-1].idx; blankAt >= 0 && blankAt < last {
		return nil, laneGateTarget{}, false, fmt.Errorf(
			"splice: step %d has no node yet and precedes the gated entry at step %d - "+
				"the lanes a plan enters cannot be sequenced before its steps are concrete",
			blankAt, last)
	}

	waits := make([]insertedWait, len(gates))
	for k := range gates {
		gates[k].target.gatePoint = gates[k].target.pointFor(orderID)
		waits[k] = insertedWait{before: gates[k].idx, step: resolvedStep{
			Action:   protocol.ActionWait,
			Node:     gates[k].target.gatePoint,
			WaitKind: WaitKindLane,
			WaitLane: gates[k].target.lane.ID,
			// The gate key: the group whose pass releases it.
			WaitGroup: groupIDOf(gates[k].target.lane),
		}}
	}
	out := insertWaits(steps, waits)

	if err := d.assertEachWaitGatesItsEntryFrom(out, from.at); err != nil {
		return nil, laneGateTarget{}, false, err
	}
	return out, gates[0].target, true, nil
}

// spliceCoreWaits is the one entry point for the waits Core inserts into a
// plan, and both create seams call it (dispatchToFleetCore for a plain order,
// buildComplexCommit for a complex one): the lane rule (spliceLaneWait), the
// turn rule (spliceTurnWaits), each with its check, and then the owner check
// over the whole plan, run on every plan. It returns the plan unchanged (the
// same slice) when nothing is inserted, and gated only when a lane wait was: a
// plan that gained only a turn wait goes out unsealed through its seam's arm.
func (d *Dispatcher) spliceCoreWaits(r nodeReads, steps []resolvedStep, orderID int64) ([]resolvedStep, laneGateTarget, bool, error) {
	return d.spliceCoreWaitsFrom(r, steps, orderID, spliceFrom{})
}

// spliceFrom is where a splice starts: the first step it may put a wait in
// front of, and the gated lane the robot is in when it reaches that step (0:
// none). A create's is the zero value, the whole plan from outside every lane.
// A re-plan's (repoint) starts after the wait the robot stands at, so the
// steps before it, which the fleet has, keep the waits they were given.
type spliceFrom struct {
	at     int
	inside int64
}

// spliceCoreWaitsFrom is spliceCoreWaits from a start point: the lane rule and
// the turn rule over steps[from.at:], each check over the same span, and the
// owner check over the whole plan. steps must carry no Core-inserted wait at or
// after from.at (withoutInsertedWaits); the steps before it are read as context
// (the step a turn wait would stand behind) and are not changed.
func (d *Dispatcher) spliceCoreWaitsFrom(r nodeReads, steps []resolvedStep, orderID int64, from spliceFrom) ([]resolvedStep, laneGateTarget, bool, error) {
	out, target, gated, err := d.spliceLaneWait(r, steps, orderID, from)
	if err != nil {
		return nil, laneGateTarget{}, false, err
	}
	if out, err = d.spliceTurnWaitsFrom(out, from.at); err != nil {
		return nil, laneGateTarget{}, false, err
	}
	if err := assertEveryWaitDeclaresAnOwner(out); err != nil {
		return nil, laneGateTarget{}, false, err
	}
	return out, target, gated, nil
}

// insertedWait is one wait Core inserts into a plan: the wait, and the index in
// the plan as given of the step it goes in front of.
type insertedWait struct {
	before int
	step   resolvedStep
}

// insertWaits is the one insert: each wait in front of the step it names, in
// the order given where two name the same step. Every step of the plan as given
// keeps its order. The waits must come in plan order (the lane walk's do).
func insertWaits(steps []resolvedStep, waits []insertedWait) []resolvedStep {
	out := make([]resolvedStep, 0, len(steps)+len(waits))
	next := 0
	for i, s := range steps {
		for next < len(waits) && waits[next].before == i {
			out = append(out, waits[next].step)
			next++
		}
		out = append(out, s)
	}
	return out
}

// assertEveryWaitDeclaresAnOwner checks, on the dispatch path, that every wait
// in a plan Core is about to persist says who advances it: WaitKindLane (this
// splice), WaitKindStation (the station's), WaitKindVacate (a plan Core
// authors) or WaitKindTurn (table_turn.go). A kind set to anything else is
// refused: no fence claims it and no floor covers it. An untagged wait, from a
// plan older than the stamp, is logged and allowed, and
// protocol.IsStationWaitKind reads it as the station's. Making it an error and
// deleting IsStationWaitKind's `== ""` arm go in one commit, or an untagged
// wait becomes unowned at the fence while passing here.
func assertEveryWaitDeclaresAnOwner(steps []resolvedStep) error {
	for i, s := range steps {
		if s.Action != protocol.ActionWait {
			continue
		}
		switch s.WaitKind {
		case WaitKindLane, WaitKindStation, WaitKindVacate, WaitKindTurn:
			continue
		case "":
			log.Printf("WAIT OWNERSHIP: step %d (%q) carries no wait_kind — reading it as station-owned "+
				"for the drain window. A wait nobody claims is one no fence guards and no floor sweeps; "+
				"if this is a NEW plan rather than one authored before the field, its author is missing "+
				"a stamp", i, s.Node)
		default:
			return fmt.Errorf("splice: step %d (%q) declares wait_kind %q, which is none of %q, %q, %q, %q — "+
				"an unrecognised owner is a wait no fence will claim",
				i, s.Node, s.WaitKind, WaitKindLane, WaitKindStation, WaitKindVacate, WaitKindTurn)
		}
	}
	return nil
}

// assertEachWaitGatesItsEntry checks that the step following every lane wait
// enters the lane that wait names: a mis-splice would ship a robot into a
// gated lane with its wait somewhere harmless. It walks the whole plan, since
// a plan can carry several waits. A lane wait with nothing after it is an
// outbound dwell, which gates the append, not an entry, and is checked
// positively (assertWaitGatesAnAppend): it stands in the lane it names, having
// picked out of it, which an inbound wait at a mark cannot satisfy.
func (d *Dispatcher) assertEachWaitGatesItsEntry(steps []resolvedStep) error {
	return d.assertEachWaitGatesItsEntryFrom(steps, 0)
}

// assertEachWaitGatesItsEntryFrom is the check over steps[from:], the span a
// re-plan spliced (repoint): the waits before it were checked when they were
// inserted, and the robot is past them.
func (d *Dispatcher) assertEachWaitGatesItsEntryFrom(steps []resolvedStep, from int) error {
	for i := from; i < len(steps); i++ {
		s := steps[i]
		if s.Action != protocol.ActionWait || s.WaitKind != WaitKindLane {
			continue
		}
		if i+1 >= len(steps) {
			if err := d.assertWaitGatesAnAppend(steps, i); err != nil {
				return err
			}
			continue
		}
		next := steps[i+1]
		node, err := d.db.GetNodeByDotName(next.Node)
		if err != nil || node == nil {
			return fmt.Errorf("splice: step after the wait (%q) does not resolve: %v", next.Node, err)
		}
		lane, err := d.db.LaneOf(node)
		if err != nil {
			return fmt.Errorf("splice: resolve lane for %q: %w", next.Node, err)
		}
		if lane == nil && s.WaitLane == 0 && s.WaitGroup != 0 && node.ParentID != nil && *node.ParentID == s.WaitGroup {
			// Released onto a flat child of its group: the robot stood at the group's
			// spot and the group's chooser sent it beside the lanes. It gates no corridor
			// now, and names the group it was released by.
			continue
		}
		if lane == nil || lane.ID != s.WaitLane {
			return fmt.Errorf("splice: the wait at step %d names lane %d but the step after it (%q) "+
				"is in %s - the wait would gate nothing", i, s.WaitLane, next.Node, nodeName(lane))
		}
	}
	return nil
}

// assertWaitGatesAnAppend is the outbound arm's body: the wait at index i ends
// the plan, so it must be a dweller standing in the lane it names, having lifted
// out of that same lane.
//
// Two facts, and each of them is what makes the dweller releasable rather than
// the silent trap an unidentified outbound wait would be:
//
//	the wait's NODE is a slot in WaitLane  — so the lane it names is the lane it
//	                                         is in: an evaluator, a floor, a cause
//	                                         vocabulary and a tripwire all key on it
//	the step BEFORE it is a pickup there   — so it is holding a blocker out of that
//	                                         lane, which is what makes an append,
//	                                         rather than an entry, the thing it waits for
func (d *Dispatcher) assertWaitGatesAnAppend(steps []resolvedStep, i int) error {
	s := steps[i]
	at, err := d.db.GetNodeByDotName(s.Node)
	if err != nil || at == nil {
		return fmt.Errorf("splice: the lane wait at step %d ends the plan, so it must be an outbound "+
			"dwell — but its own node %q does not resolve (%v), and a wait naming no real place is one "+
			"no evaluator and no floor can find", i, s.Node, err)
	}
	lane, err := d.db.LaneOf(at)
	if err != nil {
		return fmt.Errorf("splice: resolve lane for the dwell position %q: %w", s.Node, err)
	}
	if lane == nil || lane.ID != s.WaitLane {
		return fmt.Errorf("splice: the lane wait at step %d ends the plan and names lane %d, but it "+
			"stands at %q in %s - an outbound wait must be INSIDE the lane it names",
			i, s.WaitLane, s.Node, nodeName(lane))
	}
	if i == 0 {
		return fmt.Errorf("splice: the lane wait at step %d ends the plan with nothing before it - "+
			"an outbound wait gates the append of a tail for a bin the robot is already holding, so "+
			"something must have picked it up", i)
	}
	prev := steps[i-1]
	if prev.Action != protocol.ActionPickup {
		return fmt.Errorf("splice: the lane wait at step %d ends the plan but the step before it is a "+
			"%s, not a pickup - an outbound wait is where a robot holds a bin it has just lifted",
			i, prev.Action)
	}
	from, err := d.db.GetNodeByDotName(prev.Node)
	if err != nil || from == nil {
		return fmt.Errorf("splice: the pickup before the outbound wait at step %d (%q) does not resolve: %v",
			i, prev.Node, err)
	}
	fromLane, err := d.db.LaneOf(from)
	if err != nil {
		return fmt.Errorf("splice: resolve lane for %q: %w", prev.Node, err)
	}
	if fromLane == nil || fromLane.ID != s.WaitLane {
		return fmt.Errorf("splice: the outbound wait at step %d names lane %d but the pickup before it "+
			"(%q) is in %s - a dweller waits in the lane it dug out of",
			i, s.WaitLane, prev.Node, nodeName(fromLane))
	}
	return nil
}

// IsGateStaged reports whether an order is parked at a lane wait holding an
// unsealed waybill: a robot committed at a wait point whose tail only Core can
// append. It reads the wait the order is parked at (waitAt, counting waits as
// splitSegment does) and asks whether that wait is Core's, and it requires a
// vendor order, the witness that a robot is committed. The wait kind is
// durable in steps_json. An unstamped lane wait reads as an operator wait:
// visibly wrong at the fence rather than reconstructed by a fallback.
func IsGateStaged(order *orders.Order) bool {
	if order == nil || order.VendorOrderID == "" || order.StepsJSON == "" {
		return false
	}
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(order.StepsJSON), &steps); err != nil {
		// A plan that cannot be parsed cannot be appended to either — every
		// releaser unmarshals the same bytes — so no answer here rescues the
		// order. Answer false and be LOUD: the owner guards key on this, so a
		// silent false quietly hands a committed robot's wait to the station, and
		// that is worth a log line rather than a shrug.
		log.Printf("lane gate: order %d has unparseable steps_json (%v) — treating as not gate-staged; "+
			"if a robot is dwelling for this order it is now sweep-eligible", order.ID, err)
		return false
	}
	w, ok := waitAt(steps, order.WaitIndex)
	return ok && w.WaitKind == WaitKindLane
}

// dispatchGated is the valve, one function for every direction and order type:
// persist the spliced plan, create the unsealed waybill ending at the lane's
// wait point, then append its tail at once if the lane is already safe. The
// wait arrives spliced into whatever plan the order has, so splitAtWait finds
// it and the pre-wait half is the create. The plan is persisted before the
// create: the tail is rebuilt from steps_json at append time. A failed create
// is returned; a failed append is not fatal (the robot is en route to the wait
// point) and is left to the evaluator, since a retry here could duplicate
// block ids.
func (d *Dispatcher) dispatchGated(order *orders.Order, target laneGateTarget, plan []resolvedStep, loadSeq *payloads.LoadSequence, hand Hand) (string, error) {
	req, preWait, err := d.buildGatedCreate(order, target, plan, loadSeq)
	if err != nil {
		return "", err
	}
	// Claim, commit, name it (fleet_handover.go); it sets order.VendorOrderID,
	// which IsGateStaged and the tail append read. The create declares its
	// pre-wait segment's nodes (planNodes, the walk admitPlan uses), since a step
	// before the gated entry can work another lane; the gate point is a property
	// and declares nothing, so the gated lane's row is appendGateTail's to take.
	if err := d.commitToFleet(order, req, "dispatcher", hand, d.planNodes(d.db, preWait)...); err != nil {
		return "", err
	}
	return d.afterGatedCreate(order, target, plan, req.OrderID), nil
}

// buildGatedCreate is the valve's first half: the spliced plan persisted, and
// the unsealed create of its pre-wait segment built. Nothing is held and
// nothing is sent. It returns the create and the pre-wait segment, whose nodes
// the create declares.
func (d *Dispatcher) buildGatedCreate(order *orders.Order, target laneGateTarget, plan []resolvedStep, loadSeq *payloads.LoadSequence) (req fleet.CreateOrderRequest, preWait []resolvedStep, err error) {
	req, preWait, err = d.buildUnsealedCreate(order, plan, loadSeq, "gated")
	if err != nil {
		return req, nil, err
	}
	d.dbg("lane gate: order=%d vendor=%s creating unsealed %d block(s) -> wait@%s (lane %s)",
		order.ID, req.OrderID, len(req.Blocks), target.gatePoint, target.lane.Name)
	return req, preWait, nil
}

// buildUnsealedCreate persists a plan with a wait in it and builds the
// unsealed create of its pre-wait segment: the lane valve's create
// (buildGatedCreate) and a home clear's trade leg's (dispatchToFleetCore,
// heldTradePlan). Nothing is held and nothing is sent. what names the plan in
// an error ("gated", "held").
func (d *Dispatcher) buildUnsealedCreate(order *orders.Order, plan []resolvedStep, loadSeq *payloads.LoadSequence, what string) (req fleet.CreateOrderRequest, preWait []resolvedStep, err error) {
	vendorOrderID := mintVendorOrderID(order.ID)

	stepsJSON, err := json.Marshal(plan)
	if err != nil {
		return req, nil, fmt.Errorf("marshal %s plan for order %d: %w", what, order.ID, err)
	}
	if err := d.db.UpdateOrderStepsJSON(order.ID, string(stepsJSON)); err != nil {
		return req, nil, fmt.Errorf("persist %s plan for order %d: %w", what, order.ID, err)
	}
	order.StepsJSON = string(stepsJSON)

	preWait, hasWait := splitAtWait(plan)
	if !hasWait {
		return req, nil, fmt.Errorf("%s plan for order %d has no wait step", what, order.ID)
	}
	// loadSeq comes from the caller: the plain path expands a configured
	// payload's load leg, and a complex order is not expanded.
	// The carts are read once, for the robot group and the carrier keys both;
	// the keys read the order's rows against the plan just persisted.
	carts := d.capabilityBins(order)
	blocks := d.orderBlocks(order, vendorOrderID, createRun(plan, preWait, carts), loadSeq)

	// The order's own priority - the depth-derived lane boost was deleted.
	req = fleet.CreateOrderRequest{
		OrderID:    vendorOrderID,
		ExternalID: order.EdgeUUID,
		Blocks:     blocks,
		Priority:   order.Priority,
		RobotGroup: d.robotGroupForOrder(order, carts),
		Vehicle:    pinnedVehicleFor(order),
		// The claim's routing hints, if it configured any. Nil/empty is SEER
		// auto-pick, which is every order in the plant until one does.
		KeyRoute: order.KeyRoute,
		KeyTask:  order.KeyTask,
		Complete: false, // unsealed: the tail is appended when Core lets it go
	}
	return req, preWait, nil
}

// afterGatedCreate is the valve's second half, once the fleet has the create:
// the dispatched event, then the tail appended at once if the lane is already
// safe. It returns the vendor order id.
func (d *Dispatcher) afterGatedCreate(order *orders.Order, target laneGateTarget, plan []resolvedStep, vendorOrderID string) string {
	d.emitter.EmitOrderDispatched(order.ID, vendorOrderID, order.SourceNode, order.DeliveryNode)

	// The valve: an admitted order gets its tail now; a contended one is left
	// for the evaluator, under its own key (the order is already its candidate),
	// not around the fleet create, whose events it hears on this goroutine. An
	// append that leaves the order at another lane's wait is that lane's event,
	// evaluated after this lane's unlock.
	var nextLane int64
	defer func() {
		if nextLane != 0 {
			d.EvaluateLaneReleases(nextLane)
		}
	}()
	// Under the group's key, the one the evaluator takes: one group's waiters
	// compete for one group's room.
	groupID := groupIDOf(target.lane)
	unlock := d.laneGates.lock(groupID)
	defer unlock()

	// THE VALVE IS THE LANE'S, AND IT READS WAIT 0 AS THE LANE'S. A plan whose
	// first wait is another kind (a table turn in front of a lift, before the
	// lane is reached) is not this lane's to append: its first wait's own
	// releaser appends it, and the append leaves the robot at the lane wait,
	// which is that lane's event (evaluateLaneWaitAfterAppend).
	if w, at := waitAt(plan, 0); !at || w.WaitKind != WaitKindLane {
		return vendorOrderID
	}

	// Direction off the plan, exactly as the evaluator reads it.
	entry, entryIdx, isRetrieve, ok := laneEntryAfterWait(plan, 0)
	if !ok {
		log.Printf("lane gate: order %d has no actionable step after its wait - leaving staged", order.ID)
		return vendorOrderID
	}
	entryNode, err := d.db.GetNodeByDotName(entry.Node)
	if err != nil || entryNode == nil {
		log.Printf("lane gate: order %d lane entry %q unresolvable (%v) - leaving staged for the evaluator",
			order.ID, entry.Node, err)
		return vendorOrderID
	}

	// The valve is a release, and a store's release chooses its drop, through
	// the same release the group pass runs.
	if !isRetrieve {
		group, gErr := d.db.GetNode(groupID)
		if gErr != nil || group == nil {
			log.Printf("lane gate: order %d's group %d unreadable (%v) - leaving staged for the evaluator",
				order.ID, groupID, gErr)
			return vendorOrderID
		}
		c := gateCandidate{order: order, node: entryNode, lane: target.lane, entryIndex: entryIdx}
		if _, next, _ := d.releaseStoreCandidate(c, group, nil, nil, 0, nil, "lane gate open"); next != 0 {
			nextLane = next
		}
		return vendorOrderID
	}

	v, err := d.gateEntryVerdict(target.lane, order, entryNode, isRetrieve)
	if err != nil {
		log.Printf("lane gate: order %d classifier errored (%v) - leaving staged for the evaluator", order.ID, err)
		return vendorOrderID
	}
	if !v.Admitted() {
		// The refusal goes on the row, with its blocker, through the evaluator's own
		// write.
		d.recordLaneWait(order, target.lane, v)
		log.Printf("lane gate: order %d staged at %s for lane %s (%s) - awaiting release",
			order.ID, target.gatePoint, target.lane.Name, v.Cause())
		return vendorOrderID
	}
	if err := d.appendGateTail(order, "lane gate open"); err != nil {
		if !errors.Is(err, ErrAppendNotOwed) {
			log.Printf("lane gate: order %d created but tail append failed (%v) - left staged, robot holds at %s",
				order.ID, err, target.gatePoint)
		}
		return vendorOrderID
	}
	nextLane = laneWaitAfterAppend(order)
	return vendorOrderID
}

// appendGateTail appends the deferred [dropoff@slot] tail to a gate-staged
// order and seals it, binding the drop at append time: the create carried no
// dropoff block, and the tail's nodes are read from the plan, which a re-bind
// patches through repoint. No redirect overlay (patchRedirectSegments) runs
// here: the column names the last drop, and a step's node changes only with
// its step. Four sites funnel here (the valve's two, the evaluator's two), and
// every caller reloads the row and re-checks IsGateStaged under the lane's
// mutex, so the guard is a property of the row: SEER rejects duplicate block
// ids. PIN: TestGateTail_StaleStructDoesNotDoubleAppend
func (d *Dispatcher) appendGateTail(order *orders.Order, what string) error {
	if fresh, err := d.db.GetOrder(order.ID); err != nil {
		return fmt.Errorf("reload gated order %d before append: %w", order.ID, err)
	} else if fresh == nil || !IsGateStaged(fresh) {
		// Not owed, and said so: every caller stops quietly on ErrAppendNotOwed.
		d.dbg("%s: order %d is no longer awaiting a tail (wait_index=%d) — another pass appended it",
			what, order.ID, waitIndexOf(fresh))
		return fmt.Errorf("%s: order %d: %w (%w)", what, order.ID, ErrAppendNotOwed, errTailAppendedElsewhere)
	}

	var steps []resolvedStep
	if err := json.Unmarshal([]byte(order.StepsJSON), &steps); err != nil {
		return fmt.Errorf("parse gated plan for order %d: %w", order.ID, err)
	}
	segment, moreWaits, blockOffset := splitSegment(steps, order.WaitIndex)
	if segment == nil {
		return fmt.Errorf("gated order %d has no segment at wait_index %d", order.ID, order.WaitIndex)
	}

	// Hold B for a gated entry, taken here and not at the create: the create sends
	// the robot to the gate point, outside the lane, and the append is when it
	// goes in. The lane is the wait step's (WaitLane). Taken before the append and
	// released if the append fails. For an outbound dwell WaitLane is the lane
	// being left, and the take finds the row its dispatch took and inserts none.
	w, ok := waitAt(steps, order.WaitIndex)
	if !ok {
		return fmt.Errorf("gated order %d has no wait at wait_index %d", order.ID, order.WaitIndex)
	}
	// The rollback gives back what this call took and nothing else: the take
	// reports whether it inserted the row (an inbound entry) or found it there (a
	// dweller), and the rollback keys on that, per lane, so a leg inside two lanes
	// loses neither row to the other's failure.
	took, err := d.takeLaneOccupancyByID(order.ID, w.WaitLane)
	if err != nil {
		return err
	}
	if err := d.appendSegmentAndAdvance(order, segment, moreWaits, blockOffset, what); err != nil {
		// The robot never got the tail. Inbound, this call's row on this lane goes;
		// for a dweller nothing was taken. An AppendLandedError keeps the row either
		// way: the fleet took the segment and the robot is driving in.
		if took && !IsAppendLanded(err) {
			if relErr := reservations.ReleaseOccupancyForLane(d.db.DB, order.ID, w.WaitLane); relErr != nil {
				log.Printf("lanegate: rollback occupancy for order %d on lane %d after failed append: %v",
					order.ID, w.WaitLane, relErr)
			}
		}
		return err
	}
	return nil
}

// waitIndexOf reports an order's wait index, or -1 when the row is gone. Only for
// the log line above, where a nil row and a zero index must not read the same.
func waitIndexOf(o *orders.Order) int {
	if o == nil {
		return -1
	}
	return o.WaitIndex
}

// withoutInsertedWaits is a stored plan less the waits a splice inserted: the
// lane waits in front of its lane entries and the turn waits in front of its
// lifts and set-downs, the plan the splice was given. A complex order the
// fleet refused is re-queued with its spliced plan persisted, so its next pass
// must splice the unspliced plan again: twice would stack waits, a re-chosen
// pickup can enter another lane, and order_bins would shift twice. A wait with
// nothing after it gates an append (a dwelling dig leg's) and is kept.
func withoutInsertedWaits(steps []resolvedStep) []resolvedStep {
	out := steps[:0:0]
	for i, s := range steps {
		if s.Action == protocol.ActionWait && s.WaitKind == WaitKindLane && i+1 < len(steps) {
			continue
		}
		if s.Action == protocol.ActionWait && s.WaitKind == WaitKindTurn {
			continue
		}
		out = append(out, s)
	}
	return out
}
