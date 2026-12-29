package dispatch

import (
	"encoding/json"
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch/plan"
	"shingocore/store/bins"
	"shingocore/store/orders"
)

// Core holds a station release until a named bin has left a named node. A
// vacated-slot drop (plan/vacated.go) is admitted on a promise the fleet does
// not keep, so the release is taken: its manifest sync written, the drop's
// stamp held (Vacate.HeldAt), the wait Core's (coreOwnsWait, told as kind
// "vacate"); Core appends the segment (appendSegmentAndAdvance: one append per
// order and wait, then ClaimAppend's CAS) once the bin is lifted off, read from
// the lift itself (bins.LeftSince):
//
//	bins.last_lift_at > stamp.stamped_at  AND  bins.node_id <> the stamp's node
//
// A ghost eviction to _TRANSIT is no lift and a lift back onto the node is no
// leave. PIN: TestVacate_GhostEvictionDoesNotRelease

// heldDrop is one drop a release must keep: its index in the plan and the
// stamp as it will be persisted.
type heldDrop struct {
	idx int
	st  plan.Vacate
}

// vacateSince is the moment a stamp's lift must come after: when the stamp was
// written, else (a stamp written before stamped_at existed) when it was held.
func vacateSince(st plan.Vacate) time.Time {
	switch {
	case st.StampedAt != nil:
		return *st.StampedAt
	case st.HeldAt != nil:
		return *st.HeldAt
	}
	return time.Time{}
}

// segmentStart is the index of the first step after wait waitIndex, counting
// waits exactly as splitSegment does; -1 when there is no such wait.
func segmentStart(steps []resolvedStep, waitIndex int) int {
	seen := 0
	for i, s := range steps {
		if s.Action != protocol.ActionWait {
			continue
		}
		if seen == waitIndex {
			return i + 1
		}
		seen++
	}
	return -1
}

// vacateHoldsAtRelease is what a station release of order must keep: the
// fence stamps in the segment it would append whose bin has not yet left, else
// the sibling stamps siblingHolds calls for. The segment is read as it will be
// sent (after patchRedirectSegments): a stamp on a drop the redirect
// re-pointed does not count.
func (d *Dispatcher) vacateHoldsAtRelease(order *orders.Order, steps []resolvedStep) []heldDrop {
	start := segmentStart(steps, order.WaitIndex)
	stored, moreWaits, _ := splitSegment(steps, order.WaitIndex)
	if start < 0 || stored == nil {
		return nil
	}
	// Read with the set-down a set-down turn wait stands in front of: the
	// release sends the robot onto that node loaded (withSetDown).
	stored = withSetDown(steps, start, stored)
	seg := append([]resolvedStep(nil), stored...)
	d.patchRedirectSegments(seg, order, moreWaits)

	var holds []heldDrop
	var qs []bins.LeftQuery
	for k, s := range seg {
		st := plan.FenceStamp(s)
		if st == nil || stored[k].Node != s.Node {
			continue
		}
		holds = append(holds, heldDrop{idx: start + k, st: *st})
		qs = append(qs, bins.LeftQuery{Bin: st.Bin, Node: st.Node, Since: vacateSince(*st)})
	}
	if len(qs) > 0 {
		left, err := d.db.BinsLeftSince(qs)
		if err != nil {
			// Unread is not left: hold, and the floor re-reads it.
			log.Printf("dispatch: vacate: order %d: could not read whether its stamped bins left (%v) — holding", order.ID, err)
			return holds
		}
		var unmet []heldDrop
		for i, h := range holds {
			if !left[i] {
				unmet = append(unmet, h)
			}
		}
		if len(unmet) > 0 {
			return unmet
		}
	}
	return d.siblingHolds(order, steps, seg, stored, start)
}

// siblingHolds stamps a sibling's hold instead of refusing the release: this
// leg's sibling is staged with a grant in its pending segment, and this leg
// drops on a node holding a bin that sibling has claimed. One stamp per such
// drop, of its own kind and written at release (the pair is with the fleet by
// then), so no slot claim credits it (plan.PartnerStamp).
func (d *Dispatcher) siblingHolds(order *orders.Order, steps, seg, stored []resolvedStep, start int) []heldDrop {
	if order.SiblingOrderUUID == "" {
		return nil
	}
	z, err := d.db.GetOrderByUUID(order.SiblingOrderUUID)
	if err != nil || z == nil || z.Status != StatusStaged {
		return nil
	}
	zSeg, ok := d.pendingSegment(z)
	if !ok {
		return nil
	}
	granted := false
	for _, s := range zSeg {
		if plan.PartnerStamp(s) != nil {
			granted = true
			break
		}
	}
	if !granted {
		return nil
	}
	var holds []heldDrop
	for k, s := range seg {
		if s.Action != protocol.ActionDropoff || s.Node == "" || stored[k].Node != s.Node {
			continue
		}
		if plan.FenceStamp(steps[start+k]) != nil {
			continue // already stamped: a fence stamp, read above
		}
		n, err := d.db.GetNodeByDotName(s.Node)
		if err != nil || n == nil {
			continue
		}
		onNode, err := d.db.ListBinsByNode(n.ID)
		if err != nil {
			continue
		}
		for _, b := range onNode {
			if b.ClaimedBy != nil && *b.ClaimedBy == z.ID {
				holds = append(holds, heldDrop{idx: start + k, st: plan.Vacate{
					Node: s.Node, Bin: b.ID, Partner: z.ID, Kind: plan.VacateKindSibling}})
				break
			}
		}
	}
	return holds
}

// holdRelease takes a station release Core cannot append yet: the manifest
// sync (the station's count is declared now, whatever the robot does next),
// then the marks (markHeld). It is TAKEN ONCE with every mark that applies: a
// leg owed both a vacate hold and a table turn is held for both and goes only
// when both are satisfied. It runs under the station release's claim.
func (d *Dispatcher) holdRelease(env *protocol.Envelope, claim *waitClaim, p *protocol.OrderRelease,
	steps []resolvedStep, holds []heldDrop, turn bool) {
	order := claim.order
	if err := d.syncManifestForRelease(env, order, p); err != nil {
		return
	}
	// The count is final now: the carrier the segment lifts goes where it goes
	// by what it holds (place_by_contents.go). A re-point plans the rest of the
	// route again (repoint), which can add or take away waits after the released
	// one, so the holds are read again from the new plan, not carried by index.
	if d.placeByContentsAtRelease(order, steps, order.WaitIndex) {
		if again, ok := decodeSteps(order.StepsJSON); ok {
			steps = again
			holds, turn = d.vacateHoldsAtRelease(order, steps), d.turnHoldAtRelease(order, steps)
		}
	}
	if len(holds) == 0 && !turn {
		// The new route holds nothing: the release goes now, as one that was
		// never held does.
		segment, moreWaits, blockOffset := splitSegment(steps, order.WaitIndex)
		d.patchRedirectSegments(segment, order, moreWaits)
		d.dispatchFleetRelease(env, claim, segment, moreWaits, blockOffset)
		return
	}
	d.markHeld(env, claim, steps, holds, turn)
}

// markHeld is the half of a take after the count: the held stamps on the
// plan's drops and the turn's mark on its wait, the cause on the row, and the
// kind the station is told. Then it asks once more, so a lift (or a turn) that
// landed between the read and the write is not left to the floor. It writes no
// count, so the append door's turn refusal, which comes after the count was
// written, holds through it too (dispatchFleetRelease). It asks under the
// station release's claim, which the re-drivers' own claim would refuse.
func (d *Dispatcher) markHeld(env *protocol.Envelope, claim *waitClaim, steps []resolvedStep, holds []heldDrop, turn bool) {
	order := claim.order
	now := clock.Now().UTC()
	for _, h := range holds {
		st := h.st
		st.HeldAt = &now
		if st.StampedAt == nil {
			st.StampedAt = &now
		}
		steps[h.idx].Vacate = &st
	}
	waitIdx := segmentStart(steps, order.WaitIndex) - 1
	if turn && waitIdx >= 0 {
		steps[waitIdx].TurnHeldAt = &now
	}
	if err := d.storeHeldSteps(order, steps); err != nil {
		log.Printf("dispatch: release hold: order %d: %v", order.ID, err)
		d.sendError(env, order.EdgeUUID, "invalid_state", "Core could not record the hold on this order")
		return
	}
	if len(holds) > 0 {
		first := holds[0].st
		label := d.binLabel(first.Bin)
		log.Printf("dispatch: release held (vacate): order %d drops on %s, which %s must leave first (partner order %d)",
			order.ID, first.Node, label, first.Partner)
		d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseVacateWaitingLift,
			QueueParams{Destination: first.Node, VacateBin: label})
		if turn {
			d.markTurnPending()
		}
		if d.redriveVacateClaimed(claim, 0) {
			return
		}
		d.replies.SendStaged(env, order.EdgeUUID,
			fmt.Sprintf("held by Core until %s leaves %s", label, first.Node), nil, WaitKindVacate)
		return
	}
	node, t, _ := d.turnApplies(steps, order.WaitIndex)
	log.Printf("dispatch: release held (turn): order %d lifts at %s, whose table is not yet turned to %.0f°",
		order.ID, node, degrees(t.rad))
	d.setQueueReason(order, protocol.QueueWaitingForSlot, CauseTableTurning,
		QueueParams{TableNode: node, TableWantDeg: degrees(t.rad)})
	d.markTurnPending()
	if appended, _ := d.redriveTurnClaimed(order, claim); appended {
		return
	}
	d.replies.SendStaged(env, order.EdgeUUID,
		fmt.Sprintf("held by Core until the table at %s is turned", node), nil, WaitKindTurn)
}

// storeHeldSteps writes a plan whose held marks changed (a held release's
// vacate stamps, the table turn's mark, the settle mark) and keeps the claim's
// row matching it. It moves no step's node.
func (d *Dispatcher) storeHeldSteps(order *orders.Order, steps []resolvedStep) error {
	j, err := json.Marshal(steps)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if err := d.db.UpdateOrderStepsJSON(order.ID, string(j)); err != nil {
		return err
	}
	order.StepsJSON = string(j)
	return nil
}

// markSettle takes a station release whose append's outcome is not known
// (AppendUnknownError), for an Edge that keeps a release Core holds
// (protocol.OrderRelease.HoldUnsettled): the settle mark on the wait, which
// makes it Core's (coreOwnsWait), the cause on the row, and the station told
// the wait is Core's (WaitKindSettle). Its re-driver asks the fleet again
// (settle_hold.go). It runs under the station release's claim. False: nothing
// was written, and the caller answers as for an older Edge.
// PIN: TestSettleHold_AnUnknownOutcomeIsHeldForAnEdgeThatAsks
func (d *Dispatcher) markSettle(env *protocol.Envelope, claim *waitClaim, err error) bool {
	order := claim.order
	steps, ok := decodeSteps(order.StepsJSON)
	if !ok {
		return false
	}
	idx := waitPosition(steps, order.WaitIndex)
	if idx < 0 {
		return false
	}
	now := clock.Now().UTC()
	steps[idx].Settle = &plan.SettleHold{PressedAt: now, AskedAt: now, Station: env.Src.Station, Env: env.ID}
	if sErr := d.storeHeldSteps(order, steps); sErr != nil {
		log.Printf("dispatch: release hold (settle): order %d: %v", order.ID, sErr)
		return false
	}
	log.Printf("dispatch: release held (settle): order %d: %v — Core asks the fleet again", order.ID, err)
	d.db.AppendAudit("order", order.ID, "release_unsettled", "", err.Error(), "system")
	d.setQueueReason(order, protocol.QueueFleetUnavailable, CauseSegmentUnsettled, QueueParams{})
	d.replies.SendStaged(env, order.EdgeUUID,
		"held by Core until the fleet says whether it took the release", nil, WaitKindSettle)
	return true
}

// binLabel names a bin for a sentence: its label, else "bin <id>".
func (d *Dispatcher) binLabel(id int64) string {
	if b, err := d.db.GetBin(id); err == nil && b != nil && b.Label != "" {
		return b.Label
	}
	return fmt.Sprintf("bin %d", id)
}

// vacateStampsAt is what must hold before the segment after wait waitIndex
// goes: the held fence stamps in it, or, at a stored vacate wait (a plan Core
// authors), every honoured stamp in it.
func vacateStampsAt(steps []resolvedStep, waitIndex int, storedVacate bool) []plan.Vacate {
	seg, _, _ := splitSegment(steps, waitIndex)
	seg = withSetDown(steps, segmentStart(steps, waitIndex), seg)
	var out []plan.Vacate
	for _, s := range seg {
		st := plan.StampHonoured(s)
		if st == nil {
			continue
		}
		if storedVacate || (st.Partner != 0 && st.HeldAt != nil) {
			out = append(out, *st)
		}
	}
	return out
}

// RedriveVacateWaits is PopVacateHeld's re-driver: it re-asks every vacate hold
// and lets go the ones whose fact now holds; binID narrows the pass to the
// holds that name that bin, and 0 asks all of them. Returns the orders it
// released. A hold ends on the lift (RedriveVacateOnLift, and the 60 s floor
// sweepVacateWaiters), on the lifter's moot end (endedMoot), on the Core hard
// release, or on this order's own end; the lifter's cancel or failure does not
// release it (the death rule cancels this leg, HandleSwapPeerTerminal), and no
// timer does. PIN: TestVacate_CancelledPartnerDoesNotRelease
func (d *Dispatcher) RedriveVacateWaits(binID int64) []int64 {
	released, _ := d.redriveVacate(binID, 0)
	return released
}

// RedriveVacateOnLift is EventBinEnteredTransit's re-drive: binID was lifted
// by orderID's pickup. It asks the holds that name the bin and, in the same
// one read, the lifting order itself when its plan holds after its lift (a
// home clear's trade leg, whose stamp names its partner's bin: that bin may
// have left before this robot lifted, and nothing else would ask again until
// the floor).
func (d *Dispatcher) RedriveVacateOnLift(binID, orderID int64) []int64 {
	released, _ := d.redriveVacate(binID, orderID)
	return released
}

// RedriveVacate is RedriveVacateWaits also returning the home clears' partial
// moves still held on a bin that has not left (stranded candidates for the
// clear's re-run, RerunClearsFor), so a caller that re-runs reads the
// population once.
//
// Statements: ONE population read (VacateWaitCandidates, "who waits on this
// bin" — with a binID, no row when nothing waits on it); per hold it asks, one
// fact read (bins.LeftSince), and on the 0 pass one partner read per stamp
// whose bin has not left; per release, the append path (a station-released
// hold) or the compound advance (a clear's partial move).
func (d *Dispatcher) RedriveVacate(binID int64) (released, stranded []int64) {
	return d.redriveVacate(binID, 0)
}

func (d *Dispatcher) redriveVacate(binID, orderID int64) (released, stranded []int64) {
	cands, err := d.db.VacateLiftCandidates(binID, orderID)
	if err != nil {
		log.Printf("dispatch: vacate re-drive: could not read the held set: %v (the floor retries)", err)
		return nil, nil
	}
	for _, o := range cands {
		// A HOME CLEAR'S PARTIAL MOVE is held on the same fact before any robot
		// is sent (clear_home.go, clearDropHeld): the lift that empties the home
		// lets its parent advance it.
		if o.ParentOrderID != nil && o.VendorOrderID == "" {
			// A TRADE LEG NOT YET SENT waits on nothing before its lift: it was
			// held with its partner (tradePartnerReady) or demoted on a fleet
			// refusal, and this re-drive — on its floor, the vacate tick — is what
			// sends the pair again.
			if holdsAfterLift(o) {
				dispatched := false
				if err := d.advanceCompound(*o.ParentOrderID, &dispatched); err != nil {
					log.Printf("dispatch: vacate re-drive: advance clear %d: %v", *o.ParentOrderID, err)
				}
				if dispatched {
					released = append(released, o.ID)
				}
				continue
			}
			sent, held := d.redriveClearPartial(o, binID)
			if sent {
				released = append(released, o.ID)
			} else if held {
				stranded = append(stranded, o.ID)
			}
			continue
		}
		// The lifting order's own row is asked about its own stamps, which name
		// another bin.
		ask := binID
		if orderID != 0 && o.ID == orderID {
			ask = 0
		}
		if d.redriveVacateOrder(o, ask) {
			released = append(released, o.ID)
		}
	}
	return released, stranded
}

// redriveVacateOrder re-asks one hold. True when it appended the segment. A
// hold's release is Core's, so once the wait reads as Core's it takes the
// claim (waitClaim) and decides on the row read under it; a station's wait is
// never claimed here, so no station release is turned away by it.
func (d *Dispatcher) redriveVacateOrder(o *orders.Order, binID int64) bool {
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok || !coreOwnsWait(steps, o.WaitIndex) {
		return false
	}
	if w, _ := waitAt(steps, o.WaitIndex); w.WaitKind == WaitKindLane {
		return false // the lane evaluator's
	}
	claim, err := d.claimWait(o.ID, o.WaitIndex)
	if err != nil {
		return false // another releaser holds it; the hold's next event or the floor asks again
	}
	defer claim.release()
	return d.redriveVacateClaimed(claim, binID)
}

// redriveVacateClaimed is redriveVacateOrder's body, under a claim.
func (d *Dispatcher) redriveVacateClaimed(claim *waitClaim, binID int64) bool {
	o := claim.order
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok || !coreOwnsWait(steps, o.WaitIndex) {
		return false
	}
	w, _ := waitAt(steps, o.WaitIndex)
	if w.WaitKind == WaitKindLane {
		return false // the lane evaluator's
	}
	stamps := vacateStampsAt(steps, o.WaitIndex, w.WaitKind == WaitKindVacate)
	if len(stamps) == 0 {
		return false
	}
	if binID != 0 {
		named := false
		for _, st := range stamps {
			named = named || st.Bin == binID
		}
		if !named {
			return false
		}
	}
	qs := make([]bins.LeftQuery, len(stamps))
	for i, st := range stamps {
		qs[i] = bins.LeftQuery{Bin: st.Bin, Node: st.Node, Since: vacateSince(st)}
	}
	left, err := d.db.BinsLeftSince(qs)
	if err != nil {
		log.Printf("dispatch: vacate re-drive: order %d: could not read its stamped bins (%v) — still held", o.ID, err)
		return false
	}
	met, lifterGone, moot := true, false, int64(0)
	var gone plan.Vacate
	for i, st := range stamps {
		if left[i] {
			continue
		}
		if binID == 0 && st.Partner != 0 {
			if lifter, err := d.db.GetOrder(st.Partner); err == nil && lifter != nil && protocol.IsTerminal(lifter.Status) {
				if endedMoot(lifter) {
					moot = lifter.ID
					continue
				}
				lifterGone, gone = true, st
			}
		}
		met = false
	}
	if !met {
		if lifterGone && QueueCause(o.QueueCause) != CauseVacateLifterGone {
			d.setQueueReason(o, protocol.QueueWaitingForSlot, CauseVacateLifterGone,
				QueueParams{Destination: gone.Node, VacateBin: d.binLabel(gone.Bin), VacateLifterGone: true})
		}
		return false
	}
	if moot != 0 {
		log.Printf("dispatch: vacate: order %d released on the moot end of order %d, which was to lift the bin", o.ID, moot)
		d.db.AppendAudit("order", o.ID, "vacate_released_moot", "",
			fmt.Sprintf("held release appended: order %d, which was to lift the bin, ended skipped (moot)", moot), "system")
	}
	// THE OTHER HALF OF "MAY THIS SEGMENT GO": a lift at a node that turns the
	// table goes when the table reads the angle, whichever hold is met first.
	// The table turn's re-driver appends it then (table_turn_hold.go).
	if d.turnStillOwed(o, steps) {
		d.markTurnPending()
		return false
	}
	return d.appendHeldSegment(claim, steps, "vacate release")
}

// endedMoot reports whether a lifter ended MOOT in the swap death rule's own
// sense (HandleSwapPeerTerminal): skipped, and the leg that takes the line's
// bin — it found no bin to lift. Its sibling survives the death rule, so the
// sibling's hold on that bin is released. A skipped supply is not moot: it is
// a death, and the rule cancels the sibling, so its hold must not append.
func endedMoot(lifter *orders.Order) bool {
	if lifter.Status != StatusSkipped {
		return false
	}
	steps, ok := decodeSteps(lifter.StepsJSON)
	return ok && legTakesLineBin(steps, lifter.ProcessNode)
}

// sweepVacateWaiters is PopVacateHeld's floor, run on the lane floor's 60 s
// tick: every hold re-asked, and a record for each it released — a release
// the event path should have made.
func (d *Dispatcher) sweepVacateWaiters() {
	released, stranded := d.RedriveVacate(0)
	for _, id := range released {
		d.recordFloorRelease(floorWaiter{orderID: id, pop: PopVacateHeld, cause: CauseVacateWaitingLift})
	}
	// The home clear's re-run is floored on this tick too: its state (the empty
	// on the home, held by nobody, while the partial's move waits) has no event
	// of its own when a pull's soft hold is reaped.
	d.RerunClearsFor(stranded)
}
