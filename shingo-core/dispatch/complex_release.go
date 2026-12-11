package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"

	"shingo/protocol"
	"shingocore/service"
	"shingocore/store/bins"
	"shingocore/store/orders"
)

// HandleOrderRelease processes a release request for a staged (dwelling) order.
// Multi-wait support: the order's WaitIndex tracks how many wait points have
// been consumed. Each release emits only the next segment (steps between
// consecutive waits) and increments the index. The fleet order stays staged
// (complete=false) until the final segment is released.
func (d *Dispatcher) HandleOrderRelease(env *protocol.Envelope, p *protocol.OrderRelease) {
	d.dbg("order release: station=%s uuid=%s", env.Src.Station, p.OrderUUID)

	// No release-path error may fail the Edge order: the Edge routes order.error
	// by code (EdgeHandler.HandleOrderError), and only invalid_state and
	// manifest_sync_failed roll a leg back rather than fail it. A release is a
	// request about an order, not a verdict on it, so every refusal here uses one
	// of those two, an order Core cannot find for this station included.
	order, ok := d.getOwnedOrder(env, p.OrderUUID)
	if !ok {
		d.sendError(env, p.OrderUUID, "invalid_state", "order not found or access denied")
		return
	}

	// A faulted leg is mid-recovery (SEER FAILED is Core's non-terminal
	// `faulted`) and re-stages once the robot recovers; the Edge's consolidated
	// two-robot release fans out to both legs, so a release reaching a faulted leg
	// is a no-op with no reply. PIN: TestHandleOrderRelease_FaultedLegIsNoOp
	if order.Status == StatusFaulted {
		d.dbg("complex release: order %d is faulted (recovering) — no-op release, will re-stage", order.ID)
		return
	}

	// The order must be staged or in_transit (driving to its first wait, or a
	// duplicate). splitSegment alone does not gate a duplicate (for a multi-wait
	// order it returns the next wait's segment); the in_transit repeat below, the
	// gate fence and splitSegment's nil past the final wait do.
	if order.Status != StatusStaged && order.Status != StatusInTransit {
		d.sendError(env, p.OrderUUID, "invalid_state",
			fmt.Sprintf("order must be staged or in_transit to release, got %s", order.Status))
		return
	}

	// A repeat press while the robot drives between station waits: an order the
	// station already released, driving on to its next wait, also reads
	// in_transit, and splitSegment would hand it the segment after a wait nobody
	// released. So such a release, with a wait still ahead, does nothing: no error
	// (the robot is moving) and no count. echoMatches does this by the echo.
	// PIN: TestHandleOrderRelease_InTransitPastAStationWaitIsANoOp
	if p.StationWait != nil {
		if !d.echoMatches(env, order, *p.StationWait) {
			return
		}
	} else if releasedPastStationWait(order) {
		log.Printf("dispatch: release ignored: order %d is in transit past station wait %d, not re-staged since — "+
			"a repeat of the release that sent it", order.ID, order.WaitIndex-1)
		return
	}

	// The fence, one decider for every append: the station's payload is read only
	// in syncManifestForRelease, below every refusal. A wait Core owns
	// (coreOwnsWait: a lane gate's, a vacate hold's) is refused with invalid_state,
	// which the Edge handles non-terminally: only Core can know its precondition,
	// and Core itself invites the release by writing staged when the robot parks.
	// PIN: TestStationReleaseRefused_OnVacateWait
	if CoreOwnsWaitAt(order.StepsJSON, order.WaitIndex) {
		d.dbg("release refused: order %d is parked on a wait Core releases", order.ID)
		d.sendError(env, p.OrderUUID, "invalid_state", coreHeldRefusal(order))
		return
	}

	var steps []resolvedStep
	if err := json.Unmarshal([]byte(order.StepsJSON), &steps); err != nil {
		log.Printf("dispatch: release refused: order %d has unparseable steps_json: %v", order.ID, err)
		d.sendError(env, p.OrderUUID, "invalid_state", "Core could not read this order's stored steps")
		return
	}

	segment, moreWaits, blockOffset := splitSegment(steps, order.WaitIndex)
	if segment == nil {
		if order.Status == StatusInTransit {
			// Past the final wait. A leg the station already released past one
			// of its waits declares nothing again: that release carried the
			// bin's count, and a second one (a repeat press, a second screen)
			// would write a count onto a bin the first emptied. An order the
			// station never released (no station wait at all) keeps the sync.
			if stationReleased(steps, order.WaitIndex) {
				log.Printf("dispatch: release ignored: order %d is in transit past its final wait, which the station "+
					"already released — a second release declares nothing", order.ID)
				return
			}
			_ = d.syncManifestForRelease(env, order, p)
			d.dbg("complex release: order %d already in_transit with wait_index %d past final wait — no-op",
				order.ID, order.WaitIndex)
			return
		}
		d.sendError(env, p.OrderUUID, "invalid_state",
			fmt.Sprintf("wait_index %d exceeds number of waits in order", order.WaitIndex))
		return
	}

	// A drop that needs a bin gone first (a vacated-slot stamp, or a drop onto a
	// bin this leg's staged, stamped sibling claimed), or a lift at a node whose
	// table has not turned: the release is taken, its manifest sync written, and
	// Core appends the segment when the bin lifts (vacate_hold.go) or the table
	// reads the angle (table_turn_hold.go). Neither is refused.
	holds := d.vacateHoldsAtRelease(order, steps)
	turn := d.turnHoldAtRelease(order, steps)
	if len(holds) > 0 || turn {
		d.holdRelease(env, order, p, steps, holds, turn)
		return
	}

	// ── FROM HERE ON, CORE'S WRITES. Every refusal is above this line. ──
	if err := d.syncManifestForRelease(env, order, p); err != nil {
		return
	}

	// The count is final now: the carrier this segment lifts off the line goes
	// where it goes by what it holds (place_by_contents.go). A re-point plans
	// the rest of the route again (repoint), so the segment is split again from
	// the stored plan, and asked again what it must hold: a wait the re-point
	// took away can bring a stamped drop, or a turn, into this segment.
	if d.placeByContentsAtRelease(order, steps, order.WaitIndex) {
		if again, ok := decodeSteps(order.StepsJSON); ok {
			steps = again
			if holds, turn := d.vacateHoldsAtRelease(order, steps), d.turnHoldAtRelease(order, steps); len(holds) > 0 || turn {
				d.markHeld(env, order, steps, holds, turn)
				return
			}
			segment, moreWaits, blockOffset = splitSegment(steps, order.WaitIndex)
		}
	}

	d.patchRedirectSegments(segment, order, moreWaits)
	d.dispatchFleetRelease(env, order, segment, moreWaits, blockOffset)
}

// echoMatches is the echo (OrderRelease.StationWait): a release applies only to
// the station wait the order's wait_index points at, whether the robot is
// parked there or still driving to it. Anything else is a logged no-op with no
// error, since every code the Edge understands would roll a moving leg back
// or fail it:
//   - in transit: a repeat of the press that sent it on; the robot is
//     really moving;
//   - staged: the Edge named a wait Core has left or not reached, so Core
//     re-sends OrderStaged with the wait it holds and the Edge re-stages the
//     leg there instead of leaving it marked in transit.
//
// It replaces releasedPastStationWait for an Edge that sends the echo.
func (d *Dispatcher) echoMatches(env *protocol.Envelope, order *orders.Order, echo int) bool {
	steps, ok := decodeSteps(order.StepsJSON)
	var at *int
	kind := ""
	if ok {
		at, kind, _ = stationPoint(steps, order.WaitIndex)
	}
	if at != nil && *at == echo {
		return true
	}
	log.Printf("dispatch: release ignored: order %d (%s) was released for station wait %d, but its wait index %d "+
		"is %s", order.ID, order.Status, echo, order.WaitIndex, describePoint(at, kind))
	if order.Status == StatusStaged {
		d.replies.SendStaged(env, order.EdgeUUID, "re-staged: the release named another wait", at, kind)
	}
	return false
}

// describePoint renders a wait point for a log line.
func describePoint(at *int, kind string) string {
	switch {
	case at != nil:
		return fmt.Sprintf("station wait %d", *at)
	case kind == protocol.WaitKindLane:
		return "a lane wait"
	case kind == protocol.WaitKindVacate:
		return "a vacate wait (Core holds it until a bin leaves the node it drops on)"
	case kind == protocol.WaitKindTurn:
		return "a turn wait (Core holds it until the robot's table is turned)"
	default:
		return "no wait"
	}
}

// coreHeldRefusal is the sentence the station gets when it releases a wait Core
// owns (coreOwnsWait): a lane's, a vacate hold naming the bin and node, or a
// turn naming the node whose table Core is turning.
func coreHeldRefusal(order *orders.Order) string {
	steps, ok := decodeSteps(order.StepsJSON)
	if ok {
		if w, at := waitAt(steps, order.WaitIndex); at && coreWaitKind(w) == WaitKindTurn {
			return fmt.Sprintf("this order is held by Core until the table at %s is turned; Core releases it then", w.Node)
		}
		if w, at := waitAt(steps, order.WaitIndex); at && coreWaitKind(w) == WaitKindVacate {
			if st := heldVacateAfter(steps, order.WaitIndex); st != nil {
				return fmt.Sprintf("this order is held by Core until bin %d leaves %s; Core releases it then",
					st.Bin, st.Node)
			}
			return "this order is held by Core until a bin leaves the node it drops on; Core releases it then"
		}
	}
	return "this order is waiting on a lane, not on the station; Core releases it when the lane is safe"
}

// releasedPastStationWait reports whether an order is in_transit because the
// station released the wait before the one wait_index points at, and a wait is
// still ahead. It decodes the plan only for an in_transit order past wait 0; an
// ordinary staged release pays nothing. An unreadable plan answers false and
// the release meets the parse error below.
func releasedPastStationWait(order *orders.Order) bool {
	if order.Status != StatusInTransit || order.WaitIndex == 0 {
		return false
	}
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok {
		return false
	}
	if _, ahead := waitAt(steps, order.WaitIndex); !ahead {
		return false
	}
	prev, ok := waitAt(steps, order.WaitIndex-1)
	return ok && protocol.IsStationWaitKind(prev.WaitKind)
}

// stationReleased reports whether any wait before waitIndex is a station's:
// the station has released this order at least once.
func stationReleased(steps []resolvedStep, waitIndex int) bool {
	for i := 0; i < waitIndex; i++ {
		if w, ok := waitAt(steps, i); ok && protocol.IsStationWaitKind(w.WaitKind) {
			return true
		}
	}
	return false
}

// syncManifestForRelease performs the late-bind bin manifest sync at release,
// before backend.ReleaseOrder so the fleet does not proceed against an
// inconsistent manifest. p.RemainingUOP is the operator's intent: nil no
// change, 0 the bin is empty (NOTHING PULLED), >0 a partial (SEND PARTIAL
// BACK). The count is the line's: it applies to the cart the order lifts off
// the line, only while that cart stands there; an order carrying carts but
// lifting none at the line applies nothing, and only an order carrying no cart
// falls back to the bin at ProcessNode/SourceNode (findFallbackBinAtSource).
// PIN: TestHandleOrderRelease_ACountLandsOnlyOnTheCartAtTheLine
func (d *Dispatcher) syncManifestForRelease(env *protocol.Envelope, order *orders.Order, p *protocol.OrderRelease) error {
	line := order.ProcessNode
	if line == "" {
		line = order.SourceNode
	}
	// The cart the release is about is the one the order lifts off the line (its
	// row whose pick step is there): the evac cart of a swap, the line's own cart
	// of a single-cart release.
	lineCart := cartLiftedAt(order, line)
	if p.Disposition != nil {
		var binIDForAudit int64
		if lineCart != nil {
			binIDForAudit = *lineCart
		} else if b, ok := d.findFallbackBinAtSource(order); ok {
			binIDForAudit = b.ID
		}
		if binIDForAudit != 0 {
			if err := d.binManifest.AuditReleaseOverride(binIDForAudit, order.ID, p.Disposition, p.CalledBy); err != nil {
				log.Printf("dispatch: release override audit for order %d (bin %d): %v",
					order.ID, binIDForAudit, err)
			}
		}
	}

	if p.RemainingUOP == nil {
		return nil
	}

	var kind protocol.UOPDispositionKind
	if p.Disposition != nil {
		kind = p.Disposition.Kind
	}

	// The stream fence: the station whose delta scope it fences is the
	// envelope's sender, not a field the message names. Nil from an Edge that
	// predates it, which keeps the release-time bump.
	var fence *service.ReleaseFence
	if p.AsOf != nil && env != nil {
		fence = &service.ReleaseFence{Station: env.Src.Station, ReleaseFence: *p.AsOf}
	}

	if lineCart != nil {
		bin, err := d.db.GetBin(*lineCart)
		if err != nil {
			log.Printf("dispatch: release for order %d: read its bin %d: %v", order.ID, *lineCart, err)
			d.sendError(env, p.OrderUUID, "manifest_sync_failed", err.Error())
			return err
		}
		if at, lerr := d.db.GetNodeByDotName(line); lerr != nil || bin.NodeID == nil || *bin.NodeID != at.ID {
			log.Printf("dispatch: release for order %d: bin %d stands at %q, not at %q, the line its count is about "+
				"(%v) — the count is not applied", order.ID, bin.ID, bin.NodeName, line, lerr)
			return nil
		}
		if err := d.binManifest.SyncOrClearForReleasedFenced(*lineCart, order.ID, p.RemainingUOP, kind, p.CalledBy, fence); err != nil {
			log.Printf("dispatch: manifest sync on release for order %d: %v", order.ID, err)
			d.sendError(env, p.OrderUUID, "manifest_sync_failed", err.Error())
			return err
		}
		return nil
	}

	if len(order.Carts) > 0 {
		log.Printf("dispatch: release for order %d lifts none of its carts at %q — the count is about the cart at the line, so it is not applied",
			order.ID, line)
		return nil
	}
	if line == "" {
		log.Printf("dispatch: release for order %d lifts no cart at the line and has no ProcessNode/SourceNode — manifest will not clear",
			order.ID)
		return nil
	}

	fallbackBin, ok := d.findFallbackBinAtSource(order)
	if !ok {
		log.Printf("dispatch: release for order %d lifts no cart at the line and no fallback bin stands at %s — manifest will not clear",
			order.ID, line)
		return nil
	}

	log.Printf("dispatch: release for order %d lifts no cart at the line; fallback located bin %d at %s",
		order.ID, fallbackBin.ID, line)

	if err := d.binManifest.SyncOrClearForReleasedNoOwnerFenced(fallbackBin.ID, order.ID, p.RemainingUOP, p.CalledBy, fence); err != nil {
		log.Printf("dispatch: fallback manifest sync on release for order %d (bin %d): %v", order.ID, fallbackBin.ID, err)
		d.sendError(env, p.OrderUUID, "manifest_sync_failed", err.Error())
		return err
	}
	return nil
}

// patchRedirectSegments replaces the last dropoff node in the segment with
// the order's current DeliveryNode when the order was redirected while staged.
// Only the final segment is patched: intermediate segments have legitimate
// dropoffs that differ from the final destination. It trusts delivery_node to
// be the final drop; the gate's re-bind writes the column only for a last
// drop, so an interior drop is not the target here.
// PIN: TestC2aPin_ARedirectOverlayNeverReAimsTheSwapsReturnAtItsLaneDrop
func (d *Dispatcher) patchRedirectSegments(segment []resolvedStep, order *orders.Order, moreWaits bool) {
	if order.DeliveryNode == "" || moreWaits {
		return
	}
	for i := len(segment) - 1; i >= 0; i-- {
		if segment[i].Action == protocol.ActionDropoff {
			if segment[i].Node != order.DeliveryNode {
				d.dbg("complex release: patching segment dropoff %s -> %s (redirect)", segment[i].Node, order.DeliveryNode)
				segment[i].Node = order.DeliveryNode
			}
			break
		}
	}
}

// HardReleaseStagedOrder advances a dwelling order's next segment whoever owns
// its wait: the Core operator's escape hatch for a wait whose own mechanism is
// wedged. It bypasses the ownership fence on purpose, and nothing else: it
// appends through appendSegmentAndAdvance like both ordinary releasers (the
// vehicle pin, success-before-advance, retries). It sits behind the protected
// route group of the other "an engineer has decided" verbs, and its audit row
// names the actor and the wait's owner.
// PIN: TestVacate_HardReleaseOverridesAHold
func (d *Dispatcher) HardReleaseStagedOrder(orderID int64, actor string) error {
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil {
		return fmt.Errorf("hard release: order %d not found: %v", orderID, err)
	}
	if order.Status != StatusStaged && order.Status != StatusInTransit {
		return fmt.Errorf("hard release: order %d is %s — only a staged or in_transit order has a "+
			"segment left to append", orderID, order.Status)
	}
	var steps []resolvedStep
	if uErr := json.Unmarshal([]byte(order.StepsJSON), &steps); uErr != nil {
		return fmt.Errorf("hard release: order %d has an unreadable plan: %w", orderID, uErr)
	}
	segment, moreWaits, blockOffset := splitSegment(steps, order.WaitIndex)
	if segment == nil {
		return fmt.Errorf("hard release: order %d has no segment at wait_index %d — it is past its "+
			"final wait and there is nothing left to release", orderID, order.WaitIndex)
	}

	// Core-owned waits only, enforced here and not only in the UI: a station wait
	// is released by the person who can see the cell, and an untagged wait reads
	// as the station's and is refused. A station wait Core holds on a vacate
	// stamp is Core's (coreOwnsWait). PIN: TestHardReleaseIsScopedToCoreOwnedWaits
	w, ok := waitAt(steps, order.WaitIndex)
	if !ok {
		return fmt.Errorf("hard release: order %d is not parked at a wait", orderID)
	}
	if !coreOwnsWait(steps, order.WaitIndex) {
		return fmt.Errorf("hard release: order %d is parked at a STATION-owned wait at %q — release "+
			"it from the station's board, where the operator can see whether the cell is clear. "+
			"Core's hard release is for waits Core is responsible for advancing", orderID, w.Node)
	}
	owner := coreWaitKind(w)

	// The physical verdict is read and recorded, not obeyed: refusing on a busy
	// lane would remove the hatch where it is needed (a wedge in the lane
	// machinery), so the lane's answer goes into the audit and the log, an
	// informed override rather than a blind one.
	physical := "not evaluated (no lane on this entry)"
	if v, vErr := d.hardReleasePhysicalVerdict(order, steps); vErr != nil {
		physical = "COULD NOT BE READ: " + vErr.Error()
	} else if v != "" {
		physical = "REFUSED BY: " + v
	} else if v == "" {
		physical = "clear"
	}

	// A vacate hold is overridden the same way, and said out loud: the bins its
	// segment needs gone that have not been lifted off their nodes yet.
	if holds := d.vacateHoldsAtRelease(order, steps); len(holds) > 0 {
		for _, h := range holds {
			physical += fmt.Sprintf("; VACATE HOLD BYPASSED: bin %d has not been lifted off %s", h.st.Bin, h.st.Node)
		}
		log.Printf("HARD RELEASE: order %d bypasses a vacate hold (%s)", orderID, physical)
	}
	// So is the table turn: a dead turntable is what this hatch is for. The
	// angle read and the angle wanted go in the audit line.
	if node, t, applies := d.turnApplies(steps, order.WaitIndex); applies && d.turnStillOwed(order, steps) {
		physical += fmt.Sprintf("; TABLE TURN BYPASSED at %s: %s", node, d.describeTable(order, t))
		log.Printf("HARD RELEASE: order %d bypasses a table turn (%s)", orderID, physical)
	}

	d.db.AppendAudit("order", orderID, "hard_release", "",
		fmt.Sprintf("HARD RELEASE by %s: advanced past a %s-owned wait at wait_index %d. Core's "+
			"fence and the station's board were both bypassed. Physical state at the moment of "+
			"release: %s — if this was a station wait, a cell may still have been occupied",
			actor, owner, order.WaitIndex, physical), actor)
	log.Printf("HARD RELEASE: order %d advanced past a %s-owned wait by %s (physical: %s) — the "+
		"ordinary releaser for that wait did not run, which is itself worth investigating",
		orderID, owner, actor, physical)

	d.patchRedirectSegments(segment, order, moreWaits)
	if err := d.appendSegment(order, segment, moreWaits, blockOffset, "hard release", true); err != nil {
		return err
	}
	// The append may leave the order at a lane's wait: that lane's event.
	d.evaluateLaneWaitAfterAppend(order)
	return nil
}

// hardReleasePhysicalVerdict asks the ordinary admission question about the
// entry this release is about to make, purely so the override can be recorded
// against it. Returns the refusing cause (empty when the lane is clear), or an
// error when the answer could not be read.
//
// It is READ-ONLY and its answer never blocks: see the note at the call site for
// why a hatch that refuses on a busy lane is not a hatch. Deliberately reuses
// the gate's own classifier rather than a second opinion — the point is to
// record what the REAL fence would have said.
func (d *Dispatcher) hardReleasePhysicalVerdict(order *orders.Order, steps []resolvedStep) (string, error) {
	entry, _, isRetrieve, ok := laneEntryAfterWait(steps, order.WaitIndex)
	if !ok || entry.Node == "" {
		return "", nil // nothing lane-shaped after this wait
	}
	node, err := d.db.GetNodeByDotName(entry.Node)
	if err != nil || node == nil {
		return "", fmt.Errorf("entry node %q does not resolve", entry.Node)
	}
	lane, err := d.db.LaneOf(node)
	if err != nil {
		return "", err
	}
	if lane == nil {
		return "", nil // not a lane entry; nothing physical to override
	}
	v, err := d.gateEntryVerdict(lane, order, node, isRetrieve)
	if err != nil {
		return "", err
	}
	if v.Admitted() {
		return "", nil
	}
	return fmt.Sprintf("%s at %s", v.Cause(), lane.Name), nil
}

// AppendLandedError marks a failure after the fleet took the blocks: the robot
// has the segment and is driving it, whatever Core failed to write next. A
// failed release is two facts with opposite rollbacks: when the append never
// landed every row goes back and the segment can be retried; when it landed,
// dropping the occupancy row the robot drove into would declare an occupied
// corridor empty, and a retry would append it twice. Both are errors; the
// rollback arms ask which.
type AppendLandedError struct{ err error }

func (e AppendLandedError) Error() string { return e.err.Error() }
func (e AppendLandedError) Unwrap() error { return e.err }

// IsAppendLanded reports whether the fleet already has the blocks — i.e. the
// failure is downstream of the irreversible step and nothing may be rolled back.
func IsAppendLanded(err error) bool {
	var a AppendLandedError
	return errors.As(err, &a)
}

func appendLanded(err error) error { return AppendLandedError{err: err} }

// dispatchFleetRelease is the operator release's append, and its reply is chosen
// by whether the fleet took the blocks:
//
//   - Not taken: the order is still where it was at Core (wait_index and status
//     unmoved), so the Edge rolls its leg back to staged and the operator can
//     press again. invalid_state is the code that does that on every Edge.
//   - Taken (AppendLandedError): the robot has the segment and is driving it,
//     and only Core's own write after the append failed. The Edge already has
//     the leg in_transit, which is true, so nothing is sent; any code would
//     roll back or fail a moving leg. It is logged and audited on the order,
//     because the row now disagrees with the robot and someone should see why.
//
// A plan rewritten after the release read it (ErrPlanChanged) is re-cut once
// from the stored plan, so the operator's press is not lost to the exchange.
func (d *Dispatcher) dispatchFleetRelease(env *protocol.Envelope, order *orders.Order, segment []resolvedStep, moreWaits bool, blockOffset int) {
	err := d.appendSegmentAndAdvance(order, segment, moreWaits, blockOffset, "complex release")
	if errors.Is(err, ErrPlanChanged) {
		if fresh, rErr := d.db.GetOrder(order.ID); rErr == nil && fresh != nil {
			if steps, ok := decodeSteps(fresh.StepsJSON); ok {
				*order = *fresh
				segment, moreWaits, blockOffset = splitSegment(steps, order.WaitIndex)
				d.patchRedirectSegments(segment, order, moreWaits)
				err = d.appendSegmentAndAdvance(order, segment, moreWaits, blockOffset, "complex release")
			}
		}
	}
	// THE TABLE MOVED OFF ITS ANGLE between the release's read and the append
	// door's: the count is already written, so the release is held with the
	// turn's mark alone and the table turn appends it. Never refused.
	if errors.Is(err, ErrTurnNotDone) {
		if fresh, rErr := d.db.GetOrder(order.ID); rErr == nil && fresh != nil {
			if steps, ok := decodeSteps(fresh.StepsJSON); ok {
				d.markHeld(env, fresh, steps, nil, true)
				return
			}
		}
	}
	if err == nil {
		// A station release onto a lane wait is that lane's event: it is evaluated
		// now, not left to the floor.
		d.evaluateLaneWaitAfterAppend(order)
		return
	}
	if IsAppendLanded(err) {
		log.Printf("dispatch: complex release: order %d: the fleet took the segment and Core's write after it failed; "+
			"no error sent to the Edge: %v", order.ID, err)
		d.db.AppendAudit("order", order.ID, "release_append_landed", "",
			fmt.Sprintf("release appended to the fleet, then Core's own write failed: %v", err), "system")
		return
	}
	d.sendError(env, order.EdgeUUID, "invalid_state", "the fleet did not take the release: "+err.Error())
}

// ErrAppendNotOwed is an append refused because the order has ended, or its tail
// at this wait was appended by another pass. Nothing went to the fleet and
// nothing is owed: callers stop, writing no wait on the row and proposing
// nothing.
var ErrAppendNotOwed = errors.New("the order has ended or its tail was already appended")

// ErrPlanChanged is an append refused because the order's stored plan is no
// longer the one the segment was cut from: a claim exchange re-pointed a later
// pickup in between (dispatch/claim_exchange.go). Nothing went to the fleet and
// the tail is still owed; the caller re-cuts it from the stored plan.
var ErrPlanChanged = errors.New("the order's plan changed since its segment was cut")

// errTailAppendedElsewhere narrows ErrAppendNotOwed to the reload's answer: the
// order is live and another pass appended its tail. Unlike the claim's refusal,
// which a cancel also produces, the robot is moving under that pass's append.
var errTailAppendedElsewhere = errors.New("its tail was appended by another pass")

// appendSegmentAndAdvance is the one fleet-append path: convert a segment to
// blocks, append them to the order's live waybill, and only on success advance
// wait_index and take staged→in_transit. Both releasers use it, the operator's
// (dispatchFleetRelease) and the lane gate's, so the vehicle pin (seerrds
// Adapter.ReleaseOrder), success-before-advance and the IsIllegalTransition
// tolerance live once. On a failed append the order keeps wait_index and
// staged so the caller can retry; an append that landed with a witness that
// did not advance returns AppendLandedError. A lift at a turn node whose table
// has not turned is refused first (turnBackstop, ErrTurnNotDone); only the
// hard release bypasses it (appendSegment).
func (d *Dispatcher) appendSegmentAndAdvance(order *orders.Order, segment []resolvedStep, moreWaits bool, blockOffset int, what string) error {
	return d.appendSegment(order, segment, moreWaits, blockOffset, what, false)
}

// appendSegment is appendSegmentAndAdvance with the table turn's door made
// explicit: turnBypass is the hard release's audited override, and nothing
// else passes true.
func (d *Dispatcher) appendSegment(order *orders.Order, segment []resolvedStep, moreWaits bool, blockOffset int, what string, turnBypass bool) error {
	if !turnBypass {
		if err := d.turnBackstop(order, what); err != nil {
			return err
		}
	}
	blocks := d.orderBlocks(order, order.VendorOrderID, d.appendRun(order, segment, blockOffset), nil)
	complete := !moreWaits

	d.dbg("%s: order=%d vendor=%s wait_index=%d adding %d blocks complete=%v",
		what, order.ID, order.VendorOrderID, order.WaitIndex, len(blocks), complete)

	// The append is claimed on the row, not read and then made: the
	// compare-and-set touches the row only while it is non-terminal and at this
	// wait index, so a cancel or a second appender that wrote first refuses this
	// one; a cancel in the gap before the fleet call meets a terminated order at
	// the fleet. The claim records the blocks' actions (orders.block_actions).
	actions := blockActions(blocks)
	if owed, err := d.db.ClaimAppend(order.ID, order.WaitIndex, order.StepsJSON, actions); err != nil {
		return fmt.Errorf("%s: claim the append for order %d: %w", what, order.ID, err)
	} else if !owed {
		if fresh, rErr := d.db.GetOrder(order.ID); rErr == nil && fresh != nil && !protocol.IsTerminal(fresh.Status) &&
			fresh.WaitIndex == order.WaitIndex && fresh.StepsJSON != order.StepsJSON {
			log.Printf("dispatch: %s: order %d's plan changed since its segment was cut — nothing appended", what, order.ID)
			return fmt.Errorf("%s: order %d: %w", what, order.ID, ErrPlanChanged)
		}
		log.Printf("dispatch: %s: order %d has ended or its tail at wait %d was already appended — nothing appended",
			what, order.ID, order.WaitIndex)
		return fmt.Errorf("%s: order %d: %w", what, order.ID, ErrAppendNotOwed)
	}
	if err := d.backend.ReleaseOrder(order.VendorOrderID, blocks, complete); err != nil {
		log.Printf("dispatch: %s: fleet append for order %d failed: %v", what, order.ID, err)
		return err
	}

	// PAST THIS LINE THE ROBOT HAS THE SEGMENT. Nothing below can be undone.
	if order.BlockActions != nil {
		maps.Copy(order.BlockActions, actions)
	}
	newWaitIndex := order.WaitIndex + 1
	if err := d.db.UpdateOrderWaitIndex(order.ID, newWaitIndex); err != nil {
		log.Printf("dispatch: update order %d wait_index to %d: %v", order.ID, newWaitIndex, err)
		return appendLanded(fmt.Errorf("%s: order %d: the fleet took the segment but wait_index did not advance to %d — the row still says a tail is owed: %w",
			what, order.ID, newWaitIndex, err))
	}

	// Release BEFORE the in-memory wait_index bump: its audit reason renders
	// ord.WaitIndex as "released from staging (wait N)", where N names the wait
	// being LEFT. Bumping first would silently re-number every such audit line.
	if err := d.lifecycle.Release(order, "dispatcher"); err != nil {
		// Already there is not a failure: a second append (a gated entry, then the
		// dwell's own release) or a concurrent MarkInTransit leaves the order
		// in_transit, which the transition refuses. Whether the order is where the
		// transition was going decides, not the error class
		// (releaseReachedInTransit).
		if !d.releaseReachedInTransit(order, err, what) {
			// The witness advanced, so keep the caller's struct matching the row it
			// wrote even on the way out — the gate path re-reads it.
			order.WaitIndex = newWaitIndex
			if IsIllegalTransition(err) {
				log.Printf("dispatch: order %d became un-releasable mid-flight (status=%s): %v", order.ID, order.Status, err)
				return appendLanded(fmt.Errorf("%s: order %d: the fleet took the segment but the order was un-releasable (status=%s): %w",
					what, order.ID, order.Status, err))
			}
			log.Printf("dispatch: release order %d from staging: %v", order.ID, err)
			return appendLanded(fmt.Errorf("%s: order %d: the fleet took the segment but the order could not be released from staging: %w",
				what, order.ID, err))
		}
	}
	log.Printf("dispatch: %s: order %d appended %d blocks (wait %d, complete=%v)",
		what, order.ID, len(blocks), order.WaitIndex, complete)
	// Keep the caller's struct consistent with the row it just wrote — the gate
	// path re-reads it to decide whether an order is still awaiting its tail.
	order.WaitIndex = newWaitIndex
	return nil
}

// releaseReachedInTransit reports whether a refused release nevertheless left
// the order where the release was taking it: true means the caller treats it
// as complete, false that it returns AppendLandedError.
//
// Two ways to be already-there, and they are answered differently:
//
//	in_transit → in_transit   The state machine has no self-edge, so an
//	                          idempotent second append (gated ENTRY, then the
//	                          dwell's own release) surfaces as an illegal
//	                          transition. The error alone proves it — no read.
//	CAS refused               Another writer moved the row since our snapshot.
//	                          ConcurrentTransition carries the status the CAS
//	                          EXPECTED, never the one it found, so the error
//	                          cannot answer this and the row has to.
//
// The re-read checks for in_transit by name: the concurrent writer can be a
// cancel or a fail, which keep the failure path; a read error is not there.
func (d *Dispatcher) releaseReachedInTransit(order *orders.Order, err error, what string) bool {
	var it IllegalTransition
	if errors.As(err, &it) && it.From == it.To {
		d.dbg("%s: order %d was already %s when its segment was appended — the release is idempotent, not refused",
			what, order.ID, it.From)
		return true
	}
	if !IsConcurrentTransition(err) {
		return false
	}
	fresh, rerr := d.db.GetOrder(order.ID)
	if rerr != nil || fresh == nil {
		log.Printf("dispatch: order %d release CAS refused and the row could not be re-read (%v) — reporting the release as failed",
			order.ID, rerr)
		return false
	}
	if fresh.Status != StatusInTransit {
		log.Printf("dispatch: order %d release CAS refused and the row is %s, not in_transit — the release did not land: %v",
			order.ID, fresh.Status, err)
		return false
	}
	// Adopt the status we lost the race to write. The caller keeps using this
	// struct (the gate path re-reads WaitIndex off it), and leaving it saying
	// `staged` for a row that is in_transit is the stale-snapshot bug one
	// frame later.
	order.Status = fresh.Status
	log.Printf("dispatch: order %d was moved to in_transit concurrently while its segment was appended — "+
		"the release landed, not refused (%v)", order.ID, err)
	return true
}

// findFallbackBinAtSource locates the bin an order means when it carries no
// cart, for release's manifest sync and dispatch's capability decision
// (robotGroupForOrder): one definition, so the two agree. Claim first: bins
// whose claimed_by is the order (a bin mid-flight sits on _TRANSIT, so a node
// lookup would miss it), preferring the one at ProcessNode for a multi-bin
// order, else the first by id. Then the node fallback, for an order with no
// claim: bins at ProcessNode or SourceNode, a payload match first, then any
// non-empty bin.
func (d *Dispatcher) findFallbackBinAtSource(order *orders.Order) (*bins.Bin, bool) {
	// 1) Claim-first.
	claimed, err := d.db.ListBinsByClaim(order.ID)
	if err == nil && len(claimed) > 0 {
		// Multi-bin orders: prefer the bin at ProcessNode (the line —
		// where the operator's release intent applies). Falls back to
		// the first by ID if no per-line preference resolves.
		if order.ProcessNode != "" && len(claimed) > 1 {
			if procNode, perr := d.db.GetNodeByDotName(order.ProcessNode); perr == nil && procNode != nil {
				for _, b := range claimed {
					if b.NodeID != nil && *b.NodeID == procNode.ID {
						return b, true
					}
				}
			}
		}
		return claimed[0], true
	}

	// 2) Node fallback — only reached when no bin is claimed by this
	// order at all (the complex claim missed entirely, or order is in
	// a partial-state we can't reason about from claims).
	lookupNode := order.ProcessNode
	if lookupNode == "" {
		lookupNode = order.SourceNode
	}
	srcNode, err := d.db.GetNodeByDotName(lookupNode)
	if err != nil || srcNode == nil {
		return nil, false
	}
	atNode, err := d.db.ListBinsByNode(srcNode.ID)
	if err != nil || len(atNode) == 0 {
		return nil, false
	}
	// Prefer a payload-matching bin (correct in the multi-bin storage case).
	if order.PayloadCode != "" {
		for _, b := range atNode {
			if b.PayloadCode == order.PayloadCode {
				return b, true
			}
		}
	}
	// No payload match — fall back to the first bin with a non-empty
	// manifest. Skip already-cleared bins to avoid double-clearing a
	// stale empty.
	for _, b := range atNode {
		if b.PayloadCode != "" {
			return b, true
		}
	}
	return nil, false
}
