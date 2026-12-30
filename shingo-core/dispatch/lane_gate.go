package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The lane gate: a lane is gated when it has a point for its robots to dwell at,
// its mark, and every lane has one (store/nodes/marks.go). The mark buys the
// wait (where a robot stands while Core decides) and the oracle (the dropoff
// slot chosen at release, releaseStoreCandidate). Collision safety does not
// live on the mark: the physical questions are asked on every lane-entry path
// and occupancy rows are written unconditionally. docs/lanes.md, "The gate —
// where an order waits".

// laneGateReservedBy tags the mouth row the gate writes: an order's shared
// source hold (outbound) on the lane it picks from, a pull's and an in-lane
// move's alike. The tag is what separates an order holding the lane it sources
// from and a reshuffle excavating one (reservations.IsExcavation).
const laneGateReservedBy = reservations.BySourceLock

// laneWaitPoints returns every point this lane's robots may dwell at: its
// group's group_wait_points, or none (an unmarked lane, which the store refuses
// and gateTargetForLane reports). A lane has no point of its own
// (PIN: TestLaneWaitPoints_ALanesOwnPoint). It reads and never refuses: a duplicate
// point is caught where a person writes it (the seeder, the UI save) and by
// the startup census, not on the dispatch hot path, where refusing would
// strand every robot standing at that point. Points that do not read are an
// error, for a lane read as unmarked ends the order that enters it.
func (d *Dispatcher) laneWaitPoints(lane *nodes.Node) ([]string, error) {
	if lane == nil || lane.ParentID == nil {
		return nil, nil
	}
	raw, err := d.db.GetNodePropertyOrError(*lane.ParentID, PropGroupWaitPoints)
	if err != nil {
		return nil, notRead("the waiting spots of lane "+lane.Name, err)
	}
	return ParseWaitPoints(raw), nil
}

// laneHold is a (lane, mode) an order must hold to work that lane: its source
// hold, outbound, shared by the orders sourcing from the lane, held until its
// bin leaves by its mover (an in-lane move's until its set-down:
// HandleTransitForLaneGate). It refuses a dig while its holder is inside or on
// its way; an excavation passes it while the holder waits at the mark
// (digLaneTake). A store waits at the gate while any order holds it (admitLane's
// sourceHolder arm) and is kept out of the slots in front of a pulled cart by
// the burial guard (nodes.storeBurialSQL). The destination takes no hold: the
// gate's tail append and its occupancy row serialize entry.
type laneHold struct {
	laneID int64
	mode   reservations.Mode
}

// resolveOrderLaneHolds computes the mouth hold a plain order takes at
// dispatch on the lane it picks from (see laneHold): outbound, whatever the
// destination, so an in-lane move takes a pull's hold, waits at the spot and
// enters through the gate; its robot counted inside from lift to set-down is
// HandleTransitForLaneGate's. It reads no row beyond the source's lane. A
// source that is not a direct lane slot (LaneOf == nil) contributes no hold.
// There is no destination hold: every lane has a mark, so a plain order bound
// for a lane stops at the mark with its slot not chosen yet.
// PIN: TestLaneGate_ResolveHolds_EveryOrderSharesItsSourceLane
func (d *Dispatcher) resolveOrderLaneHolds(sourceNode *nodes.Node) ([]laneHold, error) {
	if sourceNode == nil {
		return nil, nil
	}
	lane, err := d.db.LaneOf(sourceNode)
	if err != nil {
		return nil, err
	}
	if lane == nil || lane.ParentID == nil {
		return nil, nil // not a lane slot, or a lane with no group: no hold
	}
	return []laneHold{{laneID: lane.ID, mode: reservations.ModeOutbound}}, nil
}

// LaneRevisitError is the tripwire on a plan shape nothing builds: a pickup in
// lane L, a later dropoff back into L, and a final destination outside L. A
// lane is held for one visit; that is honest for an in-lane move (it finishes
// in the lane) and a relay (its bin stands parked in the lane between visits),
// but not for a robot that leaves the lane and comes back, where every
// lifetime for the hold is wrong. So the shape is refused, by name, at plan
// time, the first time a door builds it.
type LaneRevisitError struct {
	Lane        string // the lane the plan picks from and later returns to
	PickupNode  string // the step it picks at
	DropoffNode string // the LATER step it drops back at
	FinalNode   string // where it actually finishes, outside the lane
}

func (e *LaneRevisitError) Error() string {
	return fmt.Sprintf("plan picks from %s at %s, later drops back into it at %s, and finishes at %s "+
		"outside the lane — a lane mouth is held once for one visit and cannot span the robot leaving "+
		"and returning. No order door builds this shape; fix the plan that did",
		e.Lane, e.PickupNode, e.DropoffNode, e.FinalNode)
}

// refuseLaneRevisit is the tripwire's walk over a coordinated plan (see
// LaneRevisitError). It returns nil for every plan a door builds. It takes no
// holds: a coordinated create bound for a lane stops at its mark, and what
// keeps a bin from being put in front of the order's target is the burial
// guard on slot choice. reads is the attempt's read of its plan (attemptNodes),
// or nil for the store.
func (d *Dispatcher) refuseLaneRevisit(steps []resolvedStep, reads nodeReads) error {
	if reads == nil {
		reads = d.db
	}
	pickedFrom := map[int64]string{} // lane -> the node this plan picked at
	var revisit *LaneRevisitError
	revisitLane := int64(0)
	finalNode, finalLane, finalResolved := "", int64(0), false

	for _, step := range steps {
		isPickup := false
		switch step.Action {
		case protocol.ActionPickup:
			isPickup = true
		case protocol.ActionDropoff:
		default:
			continue
		}
		// WHERE THE PLAN ENDS is the last actionable step, which is the same
		// answer extractEndpoints gives DeliveryNode — so the tripwire and
		// holderStillOwesTheLane's surviving arm read one definition of "final
		// destination" between them. Reset per step: only the last one counts.
		finalNode, finalLane, finalResolved = step.Node, 0, false
		if step.Node == "" {
			continue
		}
		node, err := reads.GetNodeByDotName(step.Node)
		if err != nil || node == nil {
			// A step whose node does not resolve is admission's problem, not the
			// tripwire's — and it already ran. Skipping matches admitPlan's own arm
			// on the same read, so the two walk the same steps.
			continue
		}
		lane, err := reads.LaneOf(node)
		if err != nil {
			return err
		}
		finalResolved = true
		if lane == nil || lane.ParentID == nil {
			continue
		}
		finalLane = lane.ID
		if isPickup {
			if _, seen := pickedFrom[lane.ID]; !seen {
				pickedFrom[lane.ID] = step.Node
			}
		} else if at, seen := pickedFrom[lane.ID]; seen && revisit == nil {
			// A DROP BACK INTO A LANE THIS PLAN ALREADY PICKED FROM. Not yet a
			// refusal — an in-lane move is exactly this and is legitimate. What
			// decides it is where the plan ENDS, which is not known until the walk
			// is over.
			revisit = &LaneRevisitError{Lane: lane.Name, PickupNode: at, DropoffNode: step.Node}
			revisitLane = lane.ID
		}
	}

	// A revisit is malformed only when the plan leaves the lane for good; one
	// that finishes there is an in-lane move. Fail open on an unresolved
	// ending: the tripwire cannot ask where the plan finishes, and admission
	// owns an unresolvable node.
	if revisit != nil && finalResolved && finalLane != revisitLane {
		revisit.FinalNode = finalNode
		return revisit
	}
	return nil
}

// laneAdmission is one acquireOrderLanes decision, carrying the cause the park
// needs. The refusal and its label come from one read: a second read after the
// decision could describe a hold that has since cleared, because the thing
// refusing this order is another order finishing with the lane.
type laneAdmission struct {
	admitted bool
	cause    QueueCause // zero when admitted
	err      error
}

// acquireOrderLanes takes every hold the order needs, all-or-nothing across
// modes, and on a refusal names the cause the caller parks under. A non-nil
// err is a transient DB failure; the caller parks the order under
// WAITING_FOR_SLOT. With no holds it admits at once. A conflict on a later
// mode rolls back the earlier ones (ReleaseLanesByOwner, order-scoped). The
// cause is classified after the rollback, so this order's own rows do not read
// as competing traffic.
func (d *Dispatcher) acquireOrderLanes(orderID int64, holds []laneHold) laneAdmission {
	if len(holds) == 0 {
		return laneAdmission{admitted: true}
	}
	byMode := map[reservations.Mode][]int64{}
	for _, h := range holds {
		byMode[h.mode] = append(byMode[h.mode], h.laneID)
	}
	// The acquire is taken for the order itself: a demand that re-enters
	// already holds this lane and must not refuse its own hold, a weaker row it
	// holds upgrades to its own dig (admitMouth's admitUpgrade), and its own
	// dig covers a weaker ask. laneOwnerFor, so a compound leg asks as its
	// parent.
	owner, _ := d.laneOwnerFor(orderID)
	asker := reservations.AskerFor(orderID, owner)
	for mode, lanes := range byMode {
		// No staged set: an order's own hold (resolveOrderLaneHolds) is the
		// shared outbound row, which a holder at the spot shares, and the mark
		// exemption is only ever an excavation's (digLaneTake).
		// PIN: TestDigMarkExemption_AnInLaneMoveSharesAMarkHoldersRow
		if aErr := reservations.AcquireLanesFor(d.db.DB, orderID, mode, asker, nil, laneGateReservedBy, lanes...); aErr != nil {
			if errors.Is(aErr, reservations.ErrReservationConflict) {
				// Roll back any holds taken for an earlier mode so the acquire is
				// all-or-nothing across the order's lanes. The freed lanes are
				// discarded deliberately: nothing was ever admitted into them, so no
				// dweller is waiting on this release — the caller parks and the
				// ordinary triggers re-ask.
				_, _ = reservations.ReleaseLanesByOwner(d.db.DB, orderID)
				cause, _ := d.laneRefusal(orderID, holds)
				return laneAdmission{cause: cause}
			}
			return laneAdmission{err: aErr}
		}
	}
	return laneAdmission{admitted: true}
}

// laneRefusal names a mouth refusal: its cause and the lane to show. It is read
// once, at the refusal, after this order's half-taken rows are gone (by
// acquireOrderLanes after its release, by acquireHand after its rollback), so
// it describes the lane without this order in it.
func (d *Dispatcher) laneRefusal(orderID int64, holds []laneHold) (QueueCause, string) {
	return d.causeForLaneHolds(orderID, holds), d.laneDisplayName(holds)
}

// releaseOrderLaneFor releases the order's mouth hold on the lane that contains
// node, if any: the early per-block handoff (an outbound hold drops when the bin
// leaves the lane, an inbound hold when the bin lands). Owner-scoped, and a
// no-op when no row exists. A dig claim is exempt (in ReleaseLaneHandoff's SQL,
// so there is no window between reading the mode and deleting the row): a
// dig's hold outlives several legs, and laneOwnerFor routes a leg's block
// progress to the parent that holds it.
func (d *Dispatcher) releaseOrderLaneFor(orderID int64, node *nodes.Node) error {
	if node == nil {
		return nil
	}
	lane, err := d.db.LaneOf(node)
	if err != nil {
		return err
	}
	if lane == nil {
		return nil
	}
	return reservations.ReleaseLaneHandoff(d.db.DB, orderID, lane.ID)
}

// TakeLaneOccupancy records that an order is inside the lanes it was just
// dispatched into: Hold B. Core's own dispatch decision is the entry moment,
// since nothing enters a lane Core did not send there. Both endpoints count (a
// dig leg picks out of one lane and may place into another); a node that is
// not a lane slot contributes nothing. The row arbitrates (admission reads
// it), so the error is returned, on the first failure, leaving rows already
// taken: a partial take is over-restrictive, never under.
func (d *Dispatcher) TakeLaneOccupancy(orderID int64, nodes ...*nodes.Node) error {
	lanes, err := d.lanesFor(nodes...)
	if err != nil {
		return fmt.Errorf("take occupancy for order %d: %w", orderID, err)
	}
	for _, laneID := range lanes {
		if _, err := reservations.AcquireOccupancy(d.db.DB, orderID, laneID); err != nil {
			return fmt.Errorf("take occupancy for order %d on lane %d: %w", orderID, laneID, err)
		}
	}
	return nil
}

// takeLaneOccupancyByID is TakeLaneOccupancy for a caller that already knows
// the lane: the gated append, whose lane comes off the wait step (WaitLane).
// Idempotent per (order, lane), the error returned. took reports whether this
// call inserted the row or found it there (a dweller's release re-taking its
// own source-lane row), so the append's rollback gives back only what it took.
func (d *Dispatcher) takeLaneOccupancyByID(orderID, laneID int64) (took bool, err error) {
	if laneID == 0 {
		return false, nil // not a lane-owned wait — nothing to record
	}
	took, err = reservations.AcquireOccupancy(d.db.DB, orderID, laneID)
	if err != nil {
		return false, fmt.Errorf("take occupancy for order %d on lane %d: %w", orderID, laneID, err)
	}
	return took, nil
}

// ReleaseLaneOccupancy gives back the lanes an order's robot has finished with
// at a set-down: the drop end's release, since an order that places into a lane
// never takes the pickup path. It drops all the order's rows (a dig leg has left
// its source lane by placing elsewhere) but the row of a lane where the order's
// cart is set down and not recorded, or still to be set down
// (store.ReleaseOccupancySetDown): until the record has the cart its slot reads
// empty, and a pull for a cart behind it would be let in. So the caller records
// the cart first, and calls again when the order settles. The exit release is
// HandleTransitForLaneGate's; terminalization is ReleaseByOrder's.
// PIN: TestLaneOccupancy_EndsWhenTheRobotLeavesTheLane
// PIN: TestLaneOccupancy_HeldUntilTheCartSetDownIsRecorded
func (d *Dispatcher) ReleaseLaneOccupancy(orderID int64) {
	if err := d.db.ReleaseOccupancySetDown(orderID); err != nil {
		log.Printf("lanegate: %v", err)
	}
}

// undoLaneOccupancy takes back every row an order's hand took for a robot the
// fleet then refused: nothing entered, so no cart is owed and every row goes.
func (d *Dispatcher) undoLaneOccupancy(orderID int64) {
	if err := reservations.ReleaseAllOccupancy(d.db.DB, orderID); err != nil {
		log.Printf("lanegate: undo occupancy for order %d: %v", orderID, err)
	}
}

// lanesFor maps nodes to the distinct lanes that contain them, skipping nodes
// that are not lane slots. A lane that does not read is an error: left out, its
// robot would enter it with no row to say so.
func (d *Dispatcher) lanesFor(ns ...*nodes.Node) ([]int64, error) {
	seen := make(map[int64]bool, len(ns))
	var out []int64
	for _, n := range ns {
		if n == nil {
			continue
		}
		lane, err := d.db.LaneOf(n)
		if err != nil {
			return nil, fmt.Errorf("read the lane %s stands in: %w", n.Name, err)
		}
		if lane == nil || seen[lane.ID] {
			continue
		}
		seen[lane.ID] = true
		out = append(out, lane.ID)
	}
	return out, nil
}

// laneHoldRead is one lane's mouth rows as they came back, error included. The
// error is carried rather than handled so the classification below can see the
// difference between "read it, no dig" and "could not read it".
type laneHoldRead struct {
	rows []reservations.MouthHold
	err  error
}

// classifyLaneHoldCause turns those reads into the engineer-facing cause.
// Pure, so the failed-read arm can be handed a failure directly. Precedence:
//
//	a readable foreign dig row -> lane-held-dig        (definite, and it wins)
//	otherwise any failed read  -> lane-held-unreadable (one cannot be ruled out)
//	otherwise                  -> lane-held-traffic    (definite)
//
// The hold asked is an order's shared outbound row (resolveOrderLaneHolds),
// which another order's outbound row shares, so a dig row is what refuses it,
// and only an excavation writes one. It only labels a refusal the acquire
// already made, but a dig stall and a traffic stall are investigated
// differently.
// PIN: TestClassifyLaneHoldCause_AForeignDigRowIsADig
func classifyLaneHoldCause(orderID int64, reads []laneHoldRead) QueueCause {
	unreadable := false
	for _, r := range reads {
		if r.err != nil {
			unreadable = true
			continue
		}
		for _, row := range r.rows {
			if row.OrderID != orderID && row.Mode == reservations.ModeDig {
				return CauseLaneHeldDig
			}
		}
	}
	if unreadable {
		return CauseLaneHeldUnreadable
	}
	return CauseLaneHeldTraffic
}

// causeForLaneHolds classifies a lane conflict for the engineer-facing queue
// cause. The operator's sentence is the same in every case (a hand's lane leg:
// "Waiting for lane ‹lane› — another order is using it", HandRefusal.ParkParams);
// this is the tag underneath it.
func (d *Dispatcher) causeForLaneHolds(orderID int64, holds []laneHold) QueueCause {
	reads := make([]laneHoldRead, 0, len(holds))
	for _, h := range holds {
		rows, err := reservations.ActiveMouthRows(d.db.DB, h.laneID)
		if err != nil {
			log.Printf("lanegate: mouth rows for lane %d unreadable while labelling order %d's wait: %v",
				h.laneID, orderID, err)
		}
		reads = append(reads, laneHoldRead{rows: rows, err: err})
	}
	return classifyLaneHoldCause(orderID, reads)
}

// ownsDig reports whether an order may pass a dig hold on a lane: it is the
// dig's owner or a leg of that dig (digAsker routes a leg to its parent). The
// owner arm admits a dig owner re-entering the lane its own dig holds; refusing
// it would be a wedge. A gate-staged order is one: it summons its own dig at its
// mark and keeps staged and the lane (createCompoundOrder); the pass leaves it
// there while a leg is live (hasOpenDigChapter); once none is, the chapter's
// close runs the group's pass, which sends its tail into the lane its dig still
// holds through this arm (gateEntryVerdict), and the lane is decided after
// (maybeReleaseDigOnLastBlockerOut). One spelling across admission and
// sourcing: store/reservations/dig_exclusion.go.
// PIN: TestAcquireLanesForOrder_OwnDigAdmitsTheDigOwner
func (d *Dispatcher) ownsDig(orderID, digOwner int64) bool {
	return !d.digAsker(orderID).ExcludedBy(digOwner)
}

// digAsker resolves an order ID into the (self, lane owner) pair the dig-lock
// predicate takes, reading the order to find its parent.
//
// Callers that already hold the order struct use digAskerFor and skip the
// read. The two are one rule: this one loads and delegates.
func (d *Dispatcher) digAsker(orderID int64) reservations.DigAsker {
	o, err := d.db.GetOrder(orderID)
	if err != nil || o == nil {
		// Same disposition laneOwnerFor takes on an unreadable order: treat it
		// as its own owner. It narrows the exemption to the order itself, which
		// is the conservative direction — a missed exemption is a wait, an
		// invented one is entry into a lane somebody else is excavating.
		return reservations.AskerFor(orderID, orderID)
	}
	return digAskerFor(o)
}

// digAskerFor builds the dig-lock asker from an order already in hand.
//
// THE RULE IS "parent, or self when there is none", and it is written once. It
// matches laneOwnerFor because it is the same question about lane ownership —
// laneOwnerFor exists for callers who have only an id and must pay a read for
// the answer, which most resolution sites do not.
func digAskerFor(o *orders.Order) reservations.DigAsker {
	if o == nil {
		return reservations.Anyone
	}
	owner := o.ID
	if o.ParentOrderID != nil {
		owner = *o.ParentOrderID
	}
	return reservations.AskerFor(o.ID, owner)
}

// AdmitLanesForOrder is AcquireLanesForOrder's physical question with no row
// written: admission's verdict for this order on this path, with the caller's
// skip set (skipsForEntry). The plain dispatch door asks it before building
// the order's hand, and the hand takes the mouth rows in one transaction with
// the slot, the bins and the status (DispatchHand), so no mouth row is held by
// a waiting order.
func (d *Dispatcher) AdmitLanesForOrder(order *orders.Order, sourceNode, destNode *nodes.Node, kind EntryKind) (admitted bool, cause QueueCause, laneName string, err error) {
	if order == nil {
		return false, "", "", fmt.Errorf("lane gate: no order to admit")
	}
	v, err := d.admit(admissionSituation{
		order:      order,
		sourceNode: sourceNode,
		destNode:   destNode,
		skip:       skipsForEntry(kind),
	})
	if err != nil {
		return false, "", "", err
	}
	if !v.Admitted() {
		return false, v.Cause(), v.Lane(), nil
	}
	return true, "", "", nil
}

// AcquireLanesForOrder asks admission (AdmitLanesForOrder) and then takes the
// mouth holds a plain order needs (resolveOrderLaneHolds). The mouth stays
// here: admitMouth runs under pg_advisory_xact_lock inside the acquire's own
// transaction (store/reservations/mouth.go). On a refusal it returns
// admitted=false with the cause and the contended lane's name; admitted with
// an empty cause means nothing was gated. A non-nil error is a transient DB
// failure.
func (d *Dispatcher) AcquireLanesForOrder(order *orders.Order, sourceNode, destNode *nodes.Node, kind EntryKind) (admitted bool, cause QueueCause, laneName string, err error) {
	if order == nil {
		// A caller bug, not a refusal with a cause: there is no order to park and
		// no queue row to write one onto. Same disposition as admission's own
		// nil-order arm, for the same reason.
		return false, "", "", fmt.Errorf("lane gate: no order to acquire lanes for")
	}
	// The physical questions first, through admission, with the caller's
	// skip set (skipsForEntry): there is no point taking holds on a lane not
	// open to this order.
	if admitted, cause, laneName, err := d.AdmitLanesForOrder(order, sourceNode, destNode, kind); err != nil || !admitted {
		return admitted, cause, laneName, err
	}

	holds, err := d.resolveOrderLaneHolds(sourceNode)
	if err != nil {
		return false, "", "", err
	}
	if len(holds) == 0 {
		return true, "", "", nil // nothing gated by the MOUTH — the dig is answered above
	}
	adm := d.acquireOrderLanes(order.ID, holds)
	if adm.err != nil {
		return false, "", "", adm.err
	}
	if adm.admitted {
		return true, "", "", nil
	}
	// THE CAUSE COMES FROM THE VERDICT, not from a second read taken here.
	return false, adm.cause, d.laneDisplayName(holds), nil
}

// laneDisplayName returns a human name for the first contended lane, for the
// "Waiting for a slot at ‹lane›" queue sentence.
func (d *Dispatcher) laneDisplayName(holds []laneHold) string {
	if len(holds) == 0 {
		return ""
	}
	if n, err := d.db.GetNode(holds[0].laneID); err == nil && n != nil {
		return n.Name
	}
	return ""
}

// ReleaseLanesForOrder drops all of an order's mouth holds. Used on a fleet-
// dispatch failure rollback: the robot never committed, so the hold taken by
// AcquireLanesForOrder must not linger and block the lane. Owner-scoped; a no-op
// when the order holds none.
func (d *Dispatcher) ReleaseLanesForOrder(orderID int64) error {
	_, err := reservations.ReleaseLanesByOwner(d.db.DB, orderID)
	return err
}

// laneOwnerFor resolves the order that owns a lane mouth row for a block: the
// order itself for a plain order, its complex parent for a compound child. The
// second return is "I answered": the owner-scoped releases can take the
// fallback, but the fleet demote door asks "may I delete this order's lane
// rows", and there an unreadable parent must answer no.
func (d *Dispatcher) laneOwnerFor(orderID int64) (int64, bool) {
	o, err := d.db.GetOrder(orderID)
	if err != nil || o == nil {
		log.Printf("lanegate: could not read order %d to resolve its lane owner: %v (assuming it "+
			"owns nothing it has not proved it owns)", orderID, err)
		return orderID, false
	}
	if o.ParentOrderID == nil {
		return orderID, true
	}
	return *o.ParentOrderID, true
}

// HandleTransitForLaneGate releases the owner's mouth hold and the order's
// occupancy on the lane a picked bin just left (EventBinEnteredTransit, routed
// to the compound parent for a child). A no-op when the from-node is not a lane
// or no rows are held, and when the order sets its bin down next in the same
// lane (liftStaysInLane): that lift is not an exit. It releases while the robot
// is still driving out, so a second order may be admitted into a lane the first
// is leaving: the deliberate trade against a corridor held until a drop that can
// be twenty minutes away. If two robots are ever seen in one lane, the fix is a
// real exit marker, not moving the release back to the drop. Per lane, not per
// order.
// PIN: TestOccupancy_ReleasedWhenTheRobotLeavesNotWhenItDrops
func (d *Dispatcher) HandleTransitForLaneGate(orderID, fromNodeID int64) {
	if fromNodeID == 0 {
		return
	}
	owner, _ := d.laneOwnerFor(orderID)
	node, err := d.db.GetNode(fromNodeID)
	if err != nil || node == nil {
		return
	}
	// A LIFT IS NOT AN EXIT for an in-lane move (liftStaysInLane): its robot
	// carries the cart inside the lane, so both rows stay until its set-down
	// (handleStoreBlockCompleted) or its end (TerminalizeOrder). The source row
	// keeps a dig out meanwhile, the occupancy row every other robot.
	// PIN: TestInLaneMove_TheRobotIsInsideFromItsLiftToItsSetDown
	if lane, staysIn := d.liftStaysInLane(orderID, node); staysIn {
		d.dbg("lane gate: order %d lifted in lane %s and sets down in it next — still inside, its rows "+
			"kept until that set-down", orderID, lane.Name)
		return
	}
	if err := d.releaseOrderLaneFor(owner, node); err != nil {
		log.Printf("lanegate: release hold for order %d (owner %d) on transit from node %d: %v",
			orderID, owner, fromNodeID, err)
	}
	// The two releases differ on purpose: the mouth hold is parent-owned
	// (owner), occupancy is order-owned (orderID; every writer keys it on the
	// order inside the lane). Releasing a leg's row under its parent's id
	// matches nothing.
	// PIN: TestOccupancy_ExitReleasesTheLEGsRowNotItsParents
	d.releaseOccupancyOnExit(orderID, node)
}

// releaseOccupancyOnExit drops one order's occupancy on the lane containing
// node, and re-evaluates that lane: a corridor that just emptied is what a
// dweller at its mark waits on. orderID is the order holding the row, never
// its compound parent.
func (d *Dispatcher) releaseOccupancyOnExit(orderID int64, node *nodes.Node) {
	lane, err := d.db.LaneOf(node)
	if err != nil || lane == nil {
		return
	}
	// The lift is not an exit for a dweller: a dig leg under the outbound
	// dwell lifts and stays in the lane while Core chooses its destination, and
	// its sibling legs are exempt from their parent's dig lock. Its row drops
	// when it drives out, at its tail's release (dig_dwell.go).
	if d.holdsOccupancyThroughDwell(orderID, lane.ID) {
		d.dbg("lane occupancy: order %d lifted in lane %s and is DWELLING there — the row is held until "+
			"its tail is appended and it drives out", orderID, lane.Name)
		// The dig claim is asked here too, and answers no for a dweller:
		// occupancy says whether this robot is in the corridor, the dig claim
		// whether the excavation still has work in it.
		d.maybeReleaseDigOnLastBlockerOut(lane.ID)
		return
	}
	// No wake here: the engine's lane-gate subscriber answers this event with
	// the group's pass and this lane's held legs (wireLaneGateHandlers,
	// registered after this handler, so it sees the row gone).
	d.releaseOccupancyForExitFromLane(orderID, lane)
}

// releaseOccupancyForExitFromLane is the release proper: drop the row, and the
// dig's claim with the last blocker. It does not wake the lane: the engine's
// lane-gate subscriber answers the pickout with the group's pass.
func (d *Dispatcher) releaseOccupancyForExitFromLane(orderID int64, lane *nodes.Node) {
	if err := reservations.ReleaseOccupancyForLane(d.db.DB, orderID, lane.ID); err != nil {
		log.Printf("lanegate: release occupancy for order %d on lane %d: %v", orderID, lane.ID, err)
		return
	}
	// AND THE DIG'S CLAIM GOES WITH THE LAST BLOCKER — flip 2. A robot leaving is
	// the moment to ask whether the excavation still has anything IN this lane, as
	// opposed to a transport leg still driving somewhere else. It is asked before
	// the pickout's wake (the engine's subscriber runs after this handler), so a
	// lane that just became enterable is evaluated once, with both facts in.
	d.maybeReleaseDigOnLastBlockerOut(lane.ID)
}

// holdsOccupancyThroughDwell reports whether this order is currently DWELLING in
// laneID: parked at a wait that stands inside it (dwellsInItsLane, the predicate
// the candidate walk reads). A tail bound for an append the fleet refused leaves
// it dwelling; an append that landed has indexed past the wait, so this goes
// false exactly when the release becomes correct. A read that does not answer
// answers true: the row is kept, as for a bin that cannot be read.
func (d *Dispatcher) holdsOccupancyThroughDwell(orderID, laneID int64) bool {
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil || !IsGateStaged(order) {
		return false
	}
	var steps []resolvedStep
	if json.Unmarshal([]byte(order.StepsJSON), &steps) != nil {
		return false
	}
	if w, ok := waitAt(steps, order.WaitIndex); !ok || w.WaitLane != laneID {
		return false
	}
	_, dwells, dErr := d.dwellsInItsLane(steps, order.WaitIndex)
	if dErr != nil {
		log.Printf("lane occupancy: order %d: %v — kept as dwelling in lane %d", orderID, dErr, laneID)
		return true
	}
	return dwells
}

// liftStaysInLane reports whether order's lift at node leaves it inside node's
// lane: the first set-down its plan makes after that lift is in the same lane
// (an in-lane move, or a relay parking its cart in the lane it lifted from).
// The lift is the first pickup at node in the segment being driven, after the
// last wait it passed. An order or a plan that cannot be read answers no, the
// lift's release as before; a step whose node or lane cannot be read answers
// yes: the rows are kept until the order's set-down or end, as a dweller's are
// (holdsOccupancyThroughDwell).
func (d *Dispatcher) liftStaysInLane(orderID int64, node *nodes.Node) (*nodes.Node, bool) {
	lane, err := d.db.LaneOf(node)
	if err != nil || lane == nil {
		return nil, false
	}
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil {
		return lane, false
	}
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok {
		return lane, false
	}
	lifted := false
	for _, s := range steps[waitPosition(steps, order.WaitIndex-1)+1:] {
		switch {
		case !lifted && s.Action == protocol.ActionPickup:
			at, err := d.db.GetNodeByDotName(s.Node)
			if err != nil {
				log.Printf("lane gate: order %d: pickup %q unreadable (%v) — kept inside lane %s",
					orderID, s.Node, err, lane.Name)
				return lane, true
			}
			lifted = at != nil && at.ID == node.ID
		case lifted && s.Action == protocol.ActionDropoff:
			at, err := d.db.GetNodeByDotName(s.Node)
			if err != nil {
				log.Printf("lane gate: order %d: set-down %q unreadable (%v) — kept inside lane %s",
					orderID, s.Node, err, lane.Name)
				return lane, true
			}
			if at == nil {
				return lane, false
			}
			dropLane, err := d.db.LaneOf(at)
			if err != nil {
				log.Printf("lane gate: order %d: lane of set-down %q unreadable (%v) — kept inside lane %s",
					orderID, s.Node, err, lane.Name)
				return lane, true
			}
			return lane, dropLane != nil && dropLane.ID == lane.ID
		}
	}
	return lane, false
}

// ReleaseInboundLaneForOrder releases the owner's mouth hold on the lane an
// order just dropped into (the early handoff). Fired from the store
// block-completion handler before the delivery-node early return, routed to
// the compound parent for a child. A no-op when the drop node is not a lane or
// no mouth row is held.
func (d *Dispatcher) ReleaseInboundLaneForOrder(orderID int64, dropNodeName string) {
	if dropNodeName == "" {
		return
	}
	owner, _ := d.laneOwnerFor(orderID)
	node, err := d.db.GetNodeByDotName(dropNodeName)
	if err != nil || node == nil {
		return
	}
	if err := d.releaseOrderLaneFor(owner, node); err != nil {
		log.Printf("lanegate: release hold for order %d (owner %d) on dropoff at %s: %v",
			orderID, owner, dropNodeName, err)
	}
}
