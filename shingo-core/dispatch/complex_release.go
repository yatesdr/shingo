package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"

	"shingo/protocol"
	"shingo/protocol/clock"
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
	if why := releaseClosed(order); why != "" {
		d.sendError(env, p.OrderUUID, "invalid_state", why)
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
		d.refuseCoreOwnedRelease(env, p.OrderUUID, order)
		return
	}

	var steps []resolvedStep
	if err := json.Unmarshal([]byte(order.StepsJSON), &steps); err != nil {
		log.Printf("dispatch: release refused: order %d has unparseable steps_json: %v", order.ID, err)
		d.sendError(env, p.OrderUUID, "invalid_state", "Core could not read this order's stored steps")
		return
	}

	if segment, _, _ := splitSegment(steps, order.WaitIndex); segment == nil {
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

	// THE CLAIM, before the count is written or the carrier placed: from here
	// on, the order is the one read under it (claimStationRelease).
	claim, steps, ok := d.claimStationRelease(env, p.OrderUUID, order)
	if !ok {
		return
	}
	defer claim.release()
	order = claim.order
	claim.holdUnknown = p.HoldUnsettled

	// SETTLED BEFORE ANYTHING IS WRITTEN, as a lane releaser settles: an earlier
	// press may have put this segment on the robot. Held as cut, the row advances
	// as on a sent release and this press writes no count and plans no drop.
	// Held otherwise, or no answer: refused, with nothing written.
	// PIN: TestSettle_ASecondPressAfterAnUnclearAppendWritesNothing
	if landed, err := d.settleClaimed(claim, "station release", true); landed {
		if p.RemainingUOP != nil {
			log.Printf("dispatch: release for order %d: the fleet already held the segment an earlier press sent; "+
				"this press's count (%d) is not applied", order.ID, *p.RemainingUOP)
		}
		d.evaluateLaneWaitAfterAppend(order)
		return
	} else if err != nil {
		d.replyNotSent(env, claim, err)
		return
	}
	segment, moreWaits, blockOffset := splitSegment(steps, order.WaitIndex)

	// A drop that needs a bin gone first (a vacated-slot stamp, or a drop onto a
	// bin this leg's staged, stamped sibling claimed), or a lift at a node whose
	// table has not turned: the release is taken, its manifest sync written, and
	// Core appends the segment when the bin lifts (vacate_hold.go) or the table
	// reads the angle (table_turn_hold.go). Neither is refused.
	holds := d.vacateHoldsAtRelease(order, steps)
	turn := d.turnHoldAtRelease(order, steps)
	if len(holds) > 0 || turn {
		d.holdRelease(env, claim, p, steps, holds, turn)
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
				d.markHeld(env, claim, steps, holds, turn)
				return
			}
			segment, moreWaits, blockOffset = splitSegment(steps, order.WaitIndex)
		}
	}

	d.patchRedirectSegments(segment, order, moreWaits)
	d.dispatchFleetRelease(env, claim, segment, moreWaits, blockOffset)
}

// claimStationRelease takes the order's claim at its wait for a station release
// (waitClaim) and returns it with the plan read under it. A second release at
// this wait while the first holds it is refused, having written nothing; so is
// one whose wait another releaser passed, or whose plan no longer reads or has
// no segment there. ok false: the reply is sent and no claim is held. Only
// Core's test-orders page puts two station releases at one wait (its direct tab
// calls HandleOrderRelease on the request's goroutine): a plant Edge's releases
// reach Core one at a time (messaging's readLoop), and the re-drivers claim
// only waits Core owns, which the fence refuses a station.
// PIN: TestRelease_ATurnedAwayClaimantWritesNothing
// PIN: TestHandleOrderRelease_ASecondReleaseAtTheFleetIsRefused
func (d *Dispatcher) claimStationRelease(env *protocol.Envelope, uuid string, peek *orders.Order) (*waitClaim, []resolvedStep, bool) {
	claim, err := d.claimWait(peek.ID, peek.WaitIndex)
	switch {
	case errors.Is(err, errAppendInFlight):
		d.sendError(env, uuid, "invalid_state", "another release of this order is at the fleet now: "+
			"this one was not sent")
		return nil, nil, false
	case err != nil:
		d.sendError(env, uuid, "invalid_state", "the release was not sent: "+err.Error())
		return nil, nil, false
	}
	steps, ok := decodeSteps(claim.order.StepsJSON)
	if !ok {
		claim.release()
		d.sendError(env, uuid, "invalid_state", "Core could not read this order's stored steps")
		return nil, nil, false
	}
	if segment, _, _ := splitSegment(steps, claim.order.WaitIndex); segment == nil {
		claim.release()
		d.sendError(env, uuid, "invalid_state",
			fmt.Sprintf("wait_index %d exceeds number of waits in order", claim.order.WaitIndex))
		return nil, nil, false
	}
	return claim, steps, true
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
	case kind == protocol.WaitKindSettle:
		return "a settle wait (Core holds the station's release until the fleet says whether it took it)"
	default:
		return "no wait"
	}
}

// releaseClosed is why a station release is refused before its plan is read:
// the order is not staged or in_transit, or Core has redirected it home (its
// rest is Core's, held or sent, and a release that lost the race is refused
// whatever wait it names, so the station rolls it back). "" for neither.
// PIN: TestRedirectHome_AReleaseAfterTheRedirectIsRefused
func releaseClosed(order *orders.Order) string {
	switch {
	case order.Status != StatusStaged && order.Status != StatusInTransit:
		return fmt.Sprintf("order must be staged or in_transit to release, got %s", order.Status)
	case RedirectedHome(order):
		return supersededByRedirect
	}
	return ""
}

// refuseCoreOwnedRelease answers a station release of a wait Core owns
// (coreOwnsWait) with invalid_state and coreHeldRefusal's sentence. The press
// Core holds while it settles, delivered again (pressHeld), is answered with
// nothing: Core has it, and the settle hold's re-driver answers for it.
// PIN: TestRunTwice_HeldRelease
func (d *Dispatcher) refuseCoreOwnedRelease(env *protocol.Envelope, uuid string, order *orders.Order) {
	if pressHeld(order, env) {
		log.Printf("dispatch: release ignored: order %d: Core holds this release while it settles — a repeat of "+
			"the press it holds", order.ID)
		return
	}
	d.dbg("release refused: order %d is parked on a wait Core releases", order.ID)
	d.sendError(env, uuid, "invalid_state", coreHeldRefusal(order))
}

// coreHeldRefusal is the sentence the station gets when it releases a wait Core
// owns (coreOwnsWait): a lane's, a vacate hold naming the bin and node, a turn
// naming the node whose table Core is turning, a redirect, or a release Core
// holds while it settles.
func coreHeldRefusal(order *orders.Order) string {
	steps, ok := decodeSteps(order.StepsJSON)
	if ok {
		if w, at := waitAt(steps, order.WaitIndex); at && redirectHeld(w) {
			return supersededByRedirect
		}
		if w, at := waitAt(steps, order.WaitIndex); at && coreWaitKind(w) == WaitKindTurn {
			return fmt.Sprintf("this order is held by Core until the table at %s is turned; Core releases it then", w.Node)
		}
		if w, at := waitAt(steps, order.WaitIndex); at && coreWaitKind(w) == WaitKindSettle {
			return "this order's release was sent and the robot system has not said whether it took it; " +
				"Core is asking it again, and a second release cannot send it twice"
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
	// envelope's sender, not a field the message names. A release with no
	// AsOf that names its RELEASE's row is fenced at that row (logRowFence);
	// one with neither (an Edge that predates both, or one that could not
	// fence its stream) keeps the release-time bump.
	var fence *service.ReleaseFence
	if p.AsOf != nil && env != nil {
		fence = &service.ReleaseFence{Station: env.Src.Station, ReleaseFence: *p.AsOf, Log: releaseLogRow(env, p)}
	}
	if fence == nil {
		fence = logRowFence(env, p)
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

// releaseLogRow is the RELEASE's row in the sending station's log, the anchor
// of the count the release declares: UOPDisposition's LogEra and LogID, under
// the envelope's sender. Nil when the release names no row.
func releaseLogRow(env *protocol.Envelope, p *protocol.OrderRelease) *service.LogAnchor {
	d := p.Disposition
	if env == nil || d == nil || (d.LogEra == 0 && d.LogID == 0) {
		return nil
	}
	return &service.LogAnchor{Station: env.Src.Station, Era: d.LogEra, ID: d.LogID}
}

// logRowFence is the fence of a release from a station on the log: the row
// it names and no stream position, which the manifest service applies at the
// row with no generation bump (BinManifestService.SyncOrClearForReleasedFenced).
// Nil for a release with an AsOf or with no row; it keeps the stream's fence
// or the release-time bump. syncManifestForRelease takes it for a release
// with no AsOf.
// PIN: TestLogRowFence_TheRowItNamesWithNoStreamPosition
// PIN: TestHandleOrderRelease_ALogStationsReleaseWithNoAsOfIsAppliedAtItsRow
func logRowFence(env *protocol.Envelope, p *protocol.OrderRelease) *service.ReleaseFence {
	row := releaseLogRow(env, p)
	if p.AsOf != nil || row == nil {
		return nil
	}
	return &service.ReleaseFence{Station: row.Station, Log: row}
}

// patchRedirectSegments makes the final segment's last dropoff the order's
// DeliveryNode wherever the two differ, on every release, not only after a
// redirect. Only the final segment is patched: intermediate segments have
// legitimate dropoffs that differ from the final destination. It trusts
// delivery_node to be the final drop: its writers (a repoint, a widen, a dig
// leg's dwell, the gate's re-bind) write where the plan ends, and every leg
// ends on a dropoff (TestSwapBuilders_EveryLegEndsOnADropoff).
// PIN: TestC2aPin_AGateRebindOfAnInteriorDropKeepsTheOrdersDestination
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

// HardReleaseStagedOrder is the engineer's release of an order parked at a wait
// Core owns (coreOwnsWait; a station's wait is refused, for its board). It
// decides nothing and books nothing: it asks that wait's own releaser to run
// now (askWaitsReleaser) and reports what it answered, read off the row:
// released, or still held with the cause and sentence the releaser left, which
// names the holder where it has one. A lane's verdict, a hold on a bin that has
// not left, a table that has not turned: each is respected, as for every
// release. Its audit row (auditHardRelease) says who asked and the answer. A
// held answer is a StillHeldError; any other error is a failure.
// PIN: TestVacate_TheEngineersReleaseLeavesAHoldHeldAndSaysWhy
// PIN: TestHardReleaseIsScopedToCoreOwnedWaits
func (d *Dispatcher) HardReleaseStagedOrder(orderID int64, actor string) error {
	order, err := d.db.GetOrder(orderID)
	if err != nil || order == nil {
		return fmt.Errorf("hard release: order %d not found: %v", orderID, err)
	}
	if order.Status != StatusStaged && order.Status != StatusInTransit {
		return fmt.Errorf("hard release: order %d is %s — only a staged or in_transit order has a "+
			"segment left to append", orderID, order.Status)
	}
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok {
		return fmt.Errorf("hard release: order %d has an unreadable plan", orderID)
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
	owner, wait := coreWaitKind(w), order.WaitIndex
	passWhy := d.askWaitsReleaser(order)
	answer, held := d.releaserAnswer(orderID, wait, passWhy)
	d.auditHardRelease(orderID, actor, owner, wait, answer)
	return held
}

// askWaitsReleaser runs, now, the releaser that owns the order's wait: the
// group's pass for a lane wait (every waiter of the group, ranked, under the
// group's lock), else the vacate hold's re-driver, then the table turn's (which
// sends the turn when one is owed and the robot can take it), then the settle
// hold's and the redirect's (which send again only as their floor would). Each
// takes the order's claim, so a releaser already at the wait answers for it.
// passWhy is the pass's own word on an order it did not let in
// (groupPass.held), naming the order it waits behind, the order inside the
// lane or the slot's holder.
func (d *Dispatcher) askWaitsReleaser(order *orders.Order) (passWhy error) {
	if group := d.laneWaitGroup(order); group != 0 {
		_, held := d.runGroupPass(group)
		return held[order.ID]
	}
	if d.redriveVacateOrder(order, 0) {
		return nil
	}
	if fresh, err := d.db.GetOrder(order.ID); err == nil && fresh != nil {
		d.redriveTurnOrder(fresh)
		d.redriveUnsettledOrder(fresh, clock.Now().UTC())
		d.redriveRedirectOrder(fresh)
	}
	return nil
}

// releaserAnswer is what the wait's releaser answered, read off the row:
// released when it has moved past wait; turned away while another release of
// the order holds the wait; else still held, under the row's cause, in the
// pass's words (passWhy) or the sentence the row carries. held is the answer
// the engineer is shown (StillHeldError), or a failure to read the row.
func (d *Dispatcher) releaserAnswer(orderID int64, wait int, passWhy error) (answer string, held error) {
	o, err := d.db.GetOrder(orderID)
	if err != nil || o == nil {
		answer = fmt.Sprintf("not known: the order did not read back (%v)", err)
		return answer, fmt.Errorf("hard release: order %d: %s", orderID, answer)
	}
	if o.WaitIndex > wait {
		return "released: the robot has the segment after its wait", nil
	}
	if _, busy := d.appending.Load(appendKey{order: orderID, wait: wait}); busy {
		answer = "turned away: another release of this order at this wait is at the fleet now"
		return answer, StillHeldError{OrderID: orderID, Answer: answer, inFlight: true}
	}
	why := o.QueueReason
	switch {
	case passWhy != nil:
		why = passWhy.Error()
	case why == "":
		why = "its releaser left no reason on the order"
	}
	answer = fmt.Sprintf("still held (%s): %s", o.QueueCause, why)
	return answer, StillHeldError{OrderID: orderID, Cause: o.QueueCause, Answer: answer}
}

// StillHeldError is the engineer's release answered "not released": the wait's
// releaser left the order held, in Answer's words under the row's Cause, or
// another release of it at this wait is at the fleet now (no Cause; it matches
// errAppendInFlight). It is an answer, not a fault: a door answers 200 with it
// (www apiHardReleaseOrder).
type StillHeldError struct {
	OrderID  int64
	Cause    string
	Answer   string
	inFlight bool
}

func (e StillHeldError) Error() string {
	if e.inFlight {
		return fmt.Sprintf("order %d: %s: %v", e.OrderID, e.Answer, errAppendInFlight)
	}
	return fmt.Sprintf("order %d was not released: it is %s", e.OrderID, e.Answer)
}

func (e StillHeldError) Unwrap() error {
	if e.inFlight {
		return errAppendInFlight
	}
	return nil
}

// auditHardRelease is the engineer's release's one audit row and log line: who
// asked, at which wait, and what that wait's own releaser answered.
// PIN: TestHardRelease_TheAuditRowSaysWhoAskedAndWhatTheReleaserAnswered
func (d *Dispatcher) auditHardRelease(orderID int64, actor, owner string, waitIndex int, answer string) {
	msg := fmt.Sprintf("HARD RELEASE asked by %s at a %s-owned wait at wait_index %d; its releaser answered: %s",
		actor, owner, waitIndex, answer)
	d.db.AppendAudit("order", orderID, "hard_release", "", msg, actor)
	log.Printf("HARD RELEASE: order %d: %s", orderID, msg)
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

// dispatchFleetRelease is the operator release's append, and its reply says one
// of three things, by what the fleet holds (appendSegmentAndAdvance settles a failed call):
//
//   - Sent, a segment settled as already held included: no reply. With Core's
//     own write after it failing (AppendLandedError) the Edge has the leg
//     in_transit, which is true; it is logged and audited.
//   - Not sent: the order is where it was at Core, so invalid_state rolls the
//     Edge's leg back to staged and the operator can press again.
//   - Outcome not known yet (AppendUnknownError): the same code, saying so. The
//     robot may be moving. A second press settles it before it writes
//     (HandleOrderRelease): it cannot send the segment twice, nor write its
//     count or plan its drop again over a release that went.
//
// A plan rewritten after the release read it (ErrPlanChanged) is re-cut once
// from the stored plan, so the operator's press is not lost to the exchange.
// A second release at the same wait never reaches here: its claim refused it.
func (d *Dispatcher) dispatchFleetRelease(env *protocol.Envelope, claim *waitClaim, segment []resolvedStep, moreWaits bool, blockOffset int) {
	order := claim.order
	err := d.appendSegmentAndAdvance(claim, segment, moreWaits, blockOffset, "complex release")
	if errors.Is(err, ErrPlanChanged) {
		if fresh, rErr := d.db.GetOrder(order.ID); rErr == nil && fresh != nil {
			if steps, ok := decodeSteps(fresh.StepsJSON); ok {
				*order = *fresh
				segment, moreWaits, blockOffset = splitSegment(steps, order.WaitIndex)
				d.patchRedirectSegments(segment, order, moreWaits)
				err = d.appendSegmentAndAdvance(claim, segment, moreWaits, blockOffset, "complex release")
			}
		}
	}
	// THE TABLE MOVED OFF ITS ANGLE between the release's read and the append
	// door's: the count is already written, so the release is held with the
	// turn's mark alone and the table turn appends it. Never refused.
	if errors.Is(err, ErrTurnNotDone) {
		if fresh, rErr := d.db.GetOrder(order.ID); rErr == nil && fresh != nil {
			if steps, ok := decodeSteps(fresh.StepsJSON); ok {
				*order = *fresh
				d.markHeld(env, claim, steps, nil, true)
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
	d.replyNotSent(env, claim, err)
}

// replyNotSent is the station's reply to a release that did not go, sent
// under invalid_state so the Edge rolls its leg back to staged. Outcome not
// known yet (AppendUnknownError) is not "did not take": the robot may be
// driving the segment, and the next press settles it under its claim before
// it writes anything (HandleOrderRelease), so it can send neither the segment
// nor its count twice. To an Edge that keeps a release Core holds
// (waitClaim.holdUnknown), Core takes it instead (markSettle). Otherwise the
// fleet refused it (it answered no) or it was not sent (a disagreement, a
// release not owed, a failure before the call).
// PIN: TestSettle_AnUnansweredStationReleaseSaysOutcomeNotKnown,
// TestSettle_AStationReleaseTheFleetRefusedSaysSo, TestSettle_ARecutSegmentHeldElsewhereIsRefused
func (d *Dispatcher) replyNotSent(env *protocol.Envelope, claim *waitClaim, err error) {
	order := claim.order
	if IsAppendUnknown(err) {
		if claim.holdUnknown && d.markSettle(env, claim, err) {
			return
		}
		log.Printf("dispatch: complex release: order %d: %v", order.ID, err)
		d.db.AppendAudit("order", order.ID, "release_unsettled", "", err.Error(), "system")
		d.sendError(env, order.EdgeUUID, "invalid_state", "the fleet did not answer whether it took the release: "+
			"outcome not known yet. The next press asks the fleet what it holds first, so it cannot send the release twice")
		return
	}
	if ans := FleetAnswer(err); ans != "" {
		d.sendError(env, order.EdgeUUID, "invalid_state", "the fleet refused the release: "+ans)
		return
	}
	d.sendError(env, order.EdgeUUID, "invalid_state", "the release was not sent: "+err.Error())
}

// ErrAppendNotOwed is an append this caller does not owe: the order has ended,
// its tail at this wait was appended by another pass, or another pass's append
// of it is at the fleet now (errAppendInFlight, which matches it). Nothing went
// to the fleet from this caller: callers stop, writing no wait on the row and
// proposing nothing. The pass that appended, or is appending, answers for the
// tail.
var ErrAppendNotOwed = errors.New("the order has ended or its tail was already appended")

// errAppendInFlight is a releaser turned away at its claim (claimWait): another
// releaser of this order at this wait holds it now. Nothing was taken. It
// matches ErrAppendNotOwed under errors.Is, so every caller that stops quietly
// on that stops on this; the operator's release says so in a sentence
// (HandleOrderRelease).
var errAppendInFlight error = appendInFlightError{}

type appendInFlightError struct{}

func (appendInFlightError) Error() string {
	return "another releaser of this order at this wait holds it now"
}

func (appendInFlightError) Is(target error) bool { return target == ErrAppendNotOwed }

// appendKey is one claim's place: an order at one wait.
type appendKey struct {
	order int64
	wait  int
}

// waitClaim is one releaser's hold of an order at one wait, taken at the top of
// the releaser, before the reads its choices and writes come from, and given up
// when it returns (release). Nobody waits on it: a second releaser at the same
// wait is turned away at once (errAppendInFlight) having taken nothing. order
// is the row, read once under the claim; appendSegmentAndAdvance takes a claim, so no
// append runs unclaimed, and makes one append per claim.
// PIN: TestC2cPin_ATurnedAwayPassTakesNothing
// PIN: TestRelease_ATurnedAwayClaimantWritesNothing
type waitClaim struct {
	d     *Dispatcher
	key   appendKey
	order *orders.Order
	// holdUnknown: a station release under this claim came from an Edge that
	// keeps a release Core holds (protocol.OrderRelease.HoldUnsettled).
	holdUnknown bool
}

// claimWait takes the claim on orderID at wait and reads the row under it. A
// row past wait (another releaser's append landed) is not owed
// (ErrAppendNotOwed). What the row's status allows is each releaser's own
// question.
func (d *Dispatcher) claimWait(orderID int64, wait int) (*waitClaim, error) {
	key := appendKey{order: orderID, wait: wait}
	if _, held := d.appending.LoadOrStore(key, struct{}{}); held {
		log.Printf("dispatch: order %d: another releaser holds wait %d now; this one is turned away and took nothing",
			orderID, wait)
		return nil, fmt.Errorf("order %d: %w", orderID, errAppendInFlight)
	}
	fresh, err := d.db.GetOrder(orderID)
	switch {
	case err != nil || fresh == nil:
		d.appending.Delete(key)
		return nil, fmt.Errorf("read order %d under its claim: %v", orderID, err)
	case fresh.WaitIndex != wait:
		d.appending.Delete(key)
		return nil, fmt.Errorf("order %d is past wait %d: its tail was appended by another releaser: %w",
			orderID, wait, ErrAppendNotOwed)
	}
	return &waitClaim{d: d, key: key, order: fresh}, nil
}

// release gives the claim up.
func (c *waitClaim) release() { c.d.appending.Delete(c.key) }

// ErrPlanChanged is an append refused because the order's stored plan is no
// longer the one the segment was cut from: a claim exchange re-pointed a later
// pickup in between (dispatch/claim_exchange.go). Nothing went to the fleet and
// the tail is still owed; the caller re-cuts it from the stored plan.
var ErrPlanChanged = errors.New("the order's plan changed since its segment was cut")

// appendSegmentAndAdvance is the one fleet-append path: convert a segment to
// blocks, append them to the order's live waybill, and only on success advance
// wait_index and take staged→in_transit, so the vehicle pin, success before
// advance and the IsIllegalTransition tolerance live once. A failed call is
// settled against the fleet (settleFailedAppend): sent, or AppendUnknownError,
// SegmentMismatchError or the refusal, with wait_index and staged kept for a
// retry. A landed append whose witness did not advance is AppendLandedError.
// A lift at a turn node whose table has not turned is refused first, whoever
// calls (turnBackstop, ErrTurnNotDone).
func (d *Dispatcher) appendSegmentAndAdvance(c *waitClaim, segment []resolvedStep, moreWaits bool, blockOffset int, what string) error {
	order := c.order
	if order.WaitIndex != c.key.wait {
		return fmt.Errorf("%s: order %d: this claim's append already advanced it: %w", what, order.ID, ErrAppendNotOwed)
	}
	if err := d.turnBackstop(order, what); err != nil {
		return err
	}
	blocks := d.orderBlocks(order, order.VendorOrderID, d.appendRun(order, segment, blockOffset), nil)
	complete := !moreWaits

	d.dbg("%s: order=%d vendor=%s wait_index=%d adding %d blocks complete=%v",
		what, order.ID, order.VendorOrderID, order.WaitIndex, len(blocks), complete)

	// ONE APPEND PER ORDER AND WAIT. The row's claim below changes nothing its
	// own WHERE reads and wait_index advances after the fleet call, so two
	// callers at one wait would both pass it; the caller's waitClaim is what
	// turns the second away, before it decided anything.
	// PIN: TestAppendSegment_ASecondAppendAtOneWaitIsTurnedAway

	// The append is claimed on the row, not read and then made: the CAS touches
	// the row only while it is non-terminal, at this wait and on this plan, so a
	// cancel, a rewritten plan or an append that advanced the wait refuses this
	// one; a cancel after the claim meets a terminated order at the fleet. The
	// claim records the blocks' actions (orders.block_actions).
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
	// A FAILED CALL IS SETTLED, NOT GUESSED (settleFailedAppend): the fleet
	// holding the segment as sent is landed, and the row advances below as on
	// success; a clear refusal, a disagreement or no answer returns.
	settled := ""
	if err := d.backend.ReleaseOrder(order.VendorOrderID, blocks, complete); err != nil {
		landed, out := d.settleFailedAppend(order, blocks, err)
		if out != nil {
			log.Printf("dispatch: %s: fleet append for order %d failed: %v", what, order.ID, out)
			return out
		}
		settled = landed
	}

	// PAST THIS LINE THE ROBOT HAS THE SEGMENT. Nothing below can be undone.
	if order.BlockActions != nil {
		maps.Copy(order.BlockActions, actions)
	}
	newWaitIndex := order.WaitIndex + 1
	if err := d.db.UpdateOrderWaitIndex(order.ID, order.WaitIndex, newWaitIndex); err != nil {
		log.Printf("dispatch: update order %d wait_index to %d: %v", order.ID, newWaitIndex, err)
		return appendLanded(fmt.Errorf("%s: order %d: the fleet took the segment but wait_index did not advance to %d — the row still says a tail is owed: %w",
			what, order.ID, newWaitIndex, err))
	}
	if settled != "" {
		d.noteSettled(order, order.WaitIndex, what, settled)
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
