package dispatch

import (
	"fmt"
	"log"
	"shingocore/dispatch/plan"
	"slices"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingocore/fleet"
	"shingocore/fleet/seerrds"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// reResolveComplexStepsFor is the dispatch pass's re-resolve: the same walk, with
// the order in hand so a group drop that finds no free child can ask the
// vacated-slot rule (plan.Planner.VacatedGroupChild) before it reports capacity.
// The planner grants; the grant is logged here, where the order is.
func (d *Dispatcher) reResolveComplexStepsFor(order *orders.Order, steps []resolvedStep, asker reservations.DigAsker,
	pc *pairPass) (newSteps []resolvedStep, changed bool, err error) {
	newSteps, changed, err = d.pure.ReComplexSteps(steps, plan.Need{PayloadCode: order.PayloadCode, Asker: asker,
		ProcessNode: order.ProcessNode, Order: order.ID, Sibling: d.siblingLeg(order, pc).planned()})
	if err != nil {
		return newSteps, changed, err
	}
	for i := range newSteps {
		st := newSteps[i].Vacate
		if st == nil {
			continue
		}
		var prev *vacateStamp
		if i < len(steps) {
			prev = steps[i].Vacate
		}
		stampTime(st, prev)
		if !plan.SameGrant(prev, st) {
			logVacated(order, st.Node, st.Bin, st.Partner, "group re-resolve")
		}
	}
	return newSteps, changed, nil
}

// stepsAsResolved performs a 1:1 field copy from the wire-protocol
// step shape to the dispatcher's resolvedStep shape, preserving
// whatever Node names the caller provided (NGRP or concrete). Used by
// HandleComplexOrderRequest when intake resolution fails with a
// capacity error — the original NGRP-bearing steps are preserved so
// DispatchPreparedComplex can re-attempt resolution on each replay.
func stepsAsResolved(steps []protocol.ComplexOrderStep) []resolvedStep {
	out := make([]resolvedStep, 0, len(steps))
	for _, s := range steps {
		out = append(out, resolvedStep{Action: s.Action, Node: s.Node, Empty: s.Empty,
			PayloadCode: s.PayloadCode, BinID: s.BinID, SpareNode: s.SpareNode, ElseFrom: s.ElseFrom, IfThere: s.IfThere,
			ExclusiveSlot: s.ExclusiveSlot,
			WaitKind:      s.WaitKind, Purpose: s.Purpose})
	}
	return out
}

// resolvedStepPayload is plan.StepPayload for the resolved form
// (plan.ResolvedStepPayload).
func resolvedStepPayload(step resolvedStep, orderPayload string) string {
	return plan.ResolvedStepPayload(step, orderPayload)
}

// nextDropoffResolved is plan.NextDropoffStep, for callers whose own variable
// named plan hides the package.
func nextDropoffResolved(steps []resolvedStep, from int) string {
	return plan.NextDropoffStep(steps, from)
}

// extractEndpoints returns the pickup (first actionable) and delivery (last
// actionable) nodes; a wait is skipped. It is where Core's order.DeliveryNode
// comes from (the Edge sends none), and it routes robots, not just display:
// patchRedirectSegments rewrites the final segment's last dropoff to it, which
// holds because every Edge leg ends on a dropoff
// (docs/data-model.md, "delivery_node"). It is not a leg's role
// (legTakesLineBin). The gate re-bind sets delivery_node to the lane entry,
// which on a swap is not the last dropoff, so appendGateTail does not apply
// the patch: its plan is already patched by carried index.
func extractEndpoints(steps []resolvedStep) (pickup, delivery string) {
	for _, s := range steps {
		if s.Action == protocol.ActionPickup || s.Action == protocol.ActionDropoff {
			if pickup == "" {
				pickup = s.Node
			}
			delivery = s.Node
		}
	}
	return
}

// splitAtWait returns steps up to and including the first "wait" and whether a
// wait was found. A wait-with-node produces an RDS block (BinTask=Wait) and is
// included in preWait so the robot receives the "drive to node" instruction
// before the order is staged. A bare wait (no node) is a pure split marker and
// is excluded from preWait (no block emitted).
func splitAtWait(steps []resolvedStep) (preWait []resolvedStep, hasWait bool) {
	return plan.SplitAtWait(steps)
}

// splitSegment extracts the next segment of steps to release for a given
// waitIndex: it skips past the first (waitIndex+1) waits and returns steps up
// to the next wait (or the end), whether more waits remain, and the block
// offset (the steps before the segment that produce RDS blocks).
// Wait-with-node steps produce RDS blocks (BinTask=Wait) and count toward the
// offset. Bare waits (no node) are pure split markers and do not produce blocks.
//
// Example for steps: [pickup, dropoff, wait(node), pickup, dropoff, wait, pickup, dropoff]
//
//	waitIndex=0 → segment=[pickup, dropoff] after wait₀, moreWaits=true, offset=3
//	waitIndex=1 → segment=[pickup, dropoff] after wait₁, moreWaits=false, offset=5+1
func splitSegment(steps []resolvedStep, waitIndex int) (segment []resolvedStep, moreWaits bool, blockOffset int) {
	// Find the start: skip past (waitIndex+1) wait actions.
	// waitIndex=0 means we want steps after the 1st wait.
	waitsSeen := 0
	startIdx := 0
	found := false
	for i, s := range steps {
		if s.Action == protocol.ActionWait {
			waitsSeen++
			if waitsSeen == waitIndex+1 {
				startIdx = i + 1
				found = true
				break
			}
		}
	}

	// Guard: if waitIndex exceeds the number of waits in the step list,
	// return an empty segment. This prevents a stale or duplicate release
	// from silently replaying the entire order.
	if !found {
		return nil, false, 0
	}

	// Count steps before startIdx that produce RDS blocks.
	// pickup/dropoff always produce blocks. wait-with-node produces a block
	// (BinTask=Wait). Bare waits (no node) produce no block.
	blockOffset = 0
	for i := 0; i < startIdx; i++ {
		if steps[i].Action != protocol.ActionWait || steps[i].Node != "" {
			blockOffset++
		}
	}

	// Find the end: next wait after startIdx, or end of steps.
	// A wait-with-node is included in the segment (it produces an RDS block);
	// the split happens after it. A bare wait ends the segment before it.
	endIdx := len(steps)
	for i := startIdx; i < len(steps); i++ {
		if steps[i].Action == protocol.ActionWait {
			if steps[i].Node != "" {
				// Wait-with-node: include it in segment, split after.
				endIdx = i + 1
			} else {
				// Bare wait: split before.
				endIdx = i
			}
			moreWaits = true
			break
		}
	}

	segment = steps[startIdx:endIdx]
	return
}

// widenStopsAt reports whether supply widening stops at this step: any wait but
// a lane wait — a station wait or a vacate wait, both of which separate two
// states of the world (widenSupplyPickups says why).
// PIN: TestWidenStopsAtAStationOrVacateWait
func widenStopsAt(step resolvedStep) bool {
	return step.Action == protocol.ActionWait && step.WaitKind != WaitKindLane
}

// waitsUnderItsLift is plan.WaitsUnderItsLift for steps[i] and the step after
// it, for callers whose own variable named plan hides the package.
func waitsUnderItsLift(steps []resolvedStep, i int) bool {
	return i+1 < len(steps) && plan.WaitsUnderItsLift(steps[i], steps[i+1])
}

// waitAt returns the wait step an order with this wait_index is parked at, and
// whether there is one. It counts waits exactly as splitSegment does (a bare
// wait emits no block but is still a split point), one step apart: splitSegment
// returns what goes next, this the wait whose tail has not gone out. ok=false
// when waitIndex is past the last wait, the released state: wait_index
// advances only after the fleet accepts a segment, and splitSegment reports the
// same condition as a nil segment.
func waitAt(steps []resolvedStep, waitIndex int) (resolvedStep, bool) {
	if i := waitPosition(steps, waitIndex); i >= 0 {
		return steps[i], true
	}
	return resolvedStep{}, false
}

// waitPosition is waitAt's walk, answering where the wait stands in steps: its
// index, or -1 when waitIndex is past the last wait (or negative).
func waitPosition(steps []resolvedStep, waitIndex int) int {
	if waitIndex < 0 {
		return -1
	}
	seen := 0
	for i, s := range steps {
		if s.Action != protocol.ActionWait {
			continue
		}
		if seen == waitIndex {
			return i
		}
		seen++
	}
	return -1
}

// mintVendorOrderID is the one place an order-backed fleet order id is made.
// Every block id is "<vendorOrderID>-b<n>" (mintBlockID), so the order id in
// it makes every block id unique across orders; RDS resolves a parent order
// from a bare block id (rds/orders.go), and a cross-order duplicate would
// return the wrong order rather than fail. The uuid fragment disambiguates an
// order id reused across a database reset. Vendor ids with no order row are
// made with their own prefix elsewhere: the fleet test command (fleet/seerrds),
// the send-to-node handler (www/handlers_robots.go) and the air-knife cleaning
// order (engine/cleaning.go).
func mintVendorOrderID(orderID int64) string {
	return fmt.Sprintf("%s%d-%s", VendorIDPrefix, orderID, uuid.New().String()[:8])
}

// mintBlockID hand-authors a block ID unique within a vendor order:
// "<vendorOrderID>-b<n>", and the advanced-load-sequence expansion suffixes
// "-<k>" on the same base. The vendor's HTTP API documents a repeated blockId
// on setOrder or addBlocks as refused (code 50001, "already exist"), untested
// against a plant's RDS; the fleet simulator refuses one too (PIN:
// TestReleaseOrder_ARepeatedBlockIDIsRefused). Core's record of each block
// (orders.block_actions) is keyed on it, so the id the fleet reports must be
// the id Core sent. Deterministic given (vendorOrderID, n), with no uuid,
// timestamp or counter: a refused append cut again re-sends the same ids
// (ClaimAppend's doc). Of two appends of one tail at once, Core turns the
// second away at the wait's claim (waitClaim).
func mintBlockID(vendorOrderID string, n int) string {
	return fmt.Sprintf("%s-b%d", vendorOrderID, n)
}

// stepsToBlocks converts resolved steps to fleet OrderBlocks. blockOffset shifts
// the block numbering so post-wait blocks do not collide with pre-wait ids
// already submitted. names[i] is the binTask steps[i]'s block sends, and ""
// (or a nil names) the action's default (seerrds.BinTaskForAction;
// TestStepsToBlocks_NamesNilIsToday). loadSeq, when non-nil, emits the load
// leg (the first pickup, loadLegAt) as one same-location block per named
// binTask, the one place a wire order gains blocks; every other step keeps its
// "<vendorOrderID>-b<offset+i+1>" id. Each block carries its action
// (OrderBlock.Action), recorded in orders.block_actions and read when the
// block finishes; the adapter does not send it.
func stepsToBlocks(vendorOrderID string, steps []resolvedStep, names []string, blockOffset int, loadSeq *payloads.LoadSequence) []fleet.OrderBlock {
	var blocks []fleet.OrderBlock
	expand := -1
	if loadSeq != nil {
		expand = loadLegAt(steps)
	}
	for i, s := range steps {
		base, ok := blockNumber(s, i, blockOffset)
		if !ok {
			continue
		}
		// Expand the load leg (first pickup) for a configured payload. All four
		// blocks carry the SAME location (the source); only the binTask differs,
		// matching the vendor's working same-location Postman order.
		if i == expand {
			for k, task := range loadSeq.TaskNames {
				id := mintBlockID(vendorOrderID, base)
				if k > 0 {
					id = fmt.Sprintf("%s-%d", id, k)
				}
				action := ""
				if k == loadSeq.LiftAt {
					action = protocol.ActionPickup
				}
				blocks = append(blocks, fleet.OrderBlock{
					BlockID:  id,
					Location: s.Node,
					BinTask:  task,
					Action:   action,
				})
			}
			continue
		}
		task := seerrds.BinTaskForAction(s.Action)
		if i < len(names) && names[i] != "" {
			task = names[i]
		}
		blocks = append(blocks, fleet.OrderBlock{
			BlockID:  mintBlockID(vendorOrderID, base),
			Location: s.Node,
			BinTask:  task,
			Action:   blockAction(s.Action),
		})
	}
	return blocks
}

// blockNumber is the n the block of the step at i is minted from
// (mintBlockID): its position past blockOffset, so an id never depends on what
// the block sends. ok is false for a bare wait (no node), a split point only,
// which sends no block.
func blockNumber(s resolvedStep, i, blockOffset int) (n int, ok bool) {
	if s.Action == protocol.ActionWait && s.Node == "" {
		return 0, false
	}
	return blockOffset + i + 1, true
}

// loadLegAt is the step a load sequence expands: the first pickup in steps, -1
// for none.
func loadLegAt(steps []resolvedStep) int {
	for i, s := range steps {
		if s.Action == protocol.ActionPickup {
			return i
		}
	}
	return -1
}

// blockAction is the action a block of a step with this action records: the
// step's own, when it is one of the three a block can do, else blank (a block
// that names no binTask either: seerrds.BinTaskForAction).
func blockAction(stepAction string) string {
	switch stepAction {
	case protocol.ActionPickup, protocol.ActionDropoff, protocol.ActionWait:
		return stepAction
	}
	return ""
}

// blockActions is the record of blocks as orders.block_actions holds it: each
// block's action by its id.
func blockActions(blocks []fleet.OrderBlock) map[string]string {
	out := make(map[string]string, len(blocks))
	for _, b := range blocks {
		out[b.BlockID] = b.Action
	}
	return out
}

// widenSupplyPickups lets a complex supply pickup see the loader pool, not one
// node: a pool hit rewrites the step to the bin's real node, and a dry pool is
// returned for the caller to hold under a scoped cause. Not widened: an Empty
// pickup, a removal (it clears whatever sits at the line), one anchored at a
// lane, and one at a paired position with nothing to take (the reserve's). One
// anchored at a node group is the group pick's, moved only when the swap's
// return has nowhere to land (returnLiftFrom). The anchor is the step's Group if
// set, else its Node, re-derived every pass; a rewrite stamps Group, and changed
// is set for a Group-only stamp too, since the caller persists on it. It returns
// the first non-Found result of a widened need, nil when all resolved.
// PIN: TestWidenSupplyPickups_ScopeMatrix, TestSwapThroughBuffer_AWaitingPairPicksAgain
// PIN: TestScenario_BarePairedPosition_AnIndexSwapStillFillsTheLine (integration)
func (d *Dispatcher) widenSupplyPickups(order *orders.Order, steps []resolvedStep) ([]resolvedStep, bool, *SourceResult) {
	if d.finder == nil {
		return steps, false, nil
	}
	// A need the order already holds is the reconcile's: the finder is owner-blind
	// and would park the order on its own bin. If the holds cannot be read, no
	// widening this pass. PIN: TestWidenSupplyPickups_OwnHoldSkipsFinder
	rows, rerr := d.db.ListReservationsByOrder(order.ID)
	if rerr != nil {
		log.Printf("dispatch: widen order %d: list own reservations: %v (skipping widening this tick)", order.ID, rerr)
		return steps, false, nil
	}
	var held []*heldReservation
	if len(rows) > 0 {
		held = d.allocator.resolveHeldReservations(rows)
	}
	out := slices.Clone(steps)
	changed := false
	var (
		liftFrom []int64
		liftWhy  string
		liftRead bool
	)
	for i := range out {
		step := out[i]
		if widenStopsAt(step) {
			// Widening stops at the first station or vacate wait (widenStopsAt): what
			// follows runs against a later state of the world. A lane wait is not such a
			// boundary, since what follows works the same pools, so a spliced lane wait
			// does not un-widen the supply pickups behind it.
			// PIN: TestWidenStopsAtAStationOrVacateWait
			break
		}
		if step.Action != protocol.ActionPickup || step.Empty || isRemovalPickup(step, order.ProcessNode) {
			continue
		}
		if hb := matchHeldToNeed(held, step, pickupPartSupply); hb != nil {
			// The same match the reserve reconcile keeps by; consume the hold so a second identical need can't ride the same
			// reservation past the finder.
			hb.used = true

			// A held need is skipped, but "I hold it" is not "I can still get it": a store
			// can bury the held bin, and nothing else on the complex path re-asks. So the
			// second question is asked here, only when the first says yes.
			// PIN: TestWindow4_FungibleNeedBuried_SourcesASubstitute
			buried, err := d.heldNeedUnreachable(hb)
			if err != nil {
				d.dbg("widen: order %d could not check reachability of held bin %d (%v) — keeping the hold",
					order.ID, hb.binID, err)
				continue
			}
			if buried == nil {
				continue // still reachable: nothing has changed for this need
			}
			rewritten, res := d.recalcBuriedNeed(order, hb, buried, anchorFor(step), &out[i])
			if res != nil {
				return out, changed, res
			}
			changed = changed || rewritten
			continue
		}
		anchor := anchorFor(step)
		if anchor == "" || step.BinID != 0 { // a bin it names is looked for nowhere else
			continue
		}
		n, err := d.db.GetNodeByDotName(anchor)
		if err != nil || n == nil || (n.IsSynthetic && n.NodeTypeCode != protocol.NodeClassNGRP) {
			continue // unknown anchor, or a lane's: not this seam's job
		}
		// A swap's return is asked first where it can land, once per call and
		// only for a leg with a sibling (returnLiftFrom).
		if !liftRead && order.SiblingOrderUUID != "" {
			liftFrom, liftWhy = d.returnLiftFrom(order)
			liftRead = true
		}
		if n.IsSynthetic && len(liftFrom) == 0 {
			continue // the group pick's choice stands: the return has room, or there is none
		}
		// The STEP's part when it names one: a changeover supply carries the
		// outgoing part on the order and names the incoming one on its fetch.
		res := d.finder.FindSourceForNeed(SourceNeed{
			SourceNode:   anchor,
			PayloadCode:  resolvedStepPayload(step, order.PayloadCode),
			DeliveryNode: order.DeliveryNode,
			Intent:       IntentFull,
			NodeLocal:    true,
			Asker:        digAskerFor(order),
			LiftFrom:     liftFrom,
		})
		if n.IsSynthetic && (MapFinderOutcome(res) != OutcomeFound || !slices.Contains(liftFrom, res.Node.ID)) {
			continue // no cart to lift where the return could land: the group pick's choice stands, and the return waits
		}
		if MapFinderOutcome(res) == OutcomeWait {
			if src, _ := d.allocator.elseFrom(order, step); src != "" {
				continue // a paired position with nothing to take: the reserve waits for its bin or fetches one (missPickup)
			}
		}
		switch MapFinderOutcome(res) {
		case OutcomeFound:
			if res.PassedOver != nil {
				d.noteSwapThroughBuffer(order, res.Node.Name, res.PassedOver, liftWhy)
			}
			if res.Node.Name != step.Node {
				d.dbg("widen: order %d supply pickup %s → %s (pool hit, anchor %s)",
					order.ID, step.Node, res.Node.Name, anchor)
				out[i].Node = res.Node.Name
				out[i].Group = anchor
				changed = true
			} else if out[i].Group != anchor && step.Group != "" {
				// Anchor came from a prior rewrite's Group and the pool now
				// resolves back to a node matching the current name — keep the
				// stamp coherent, and set changed EXPLICITLY: the persist
				// trigger cannot see a Group-only write through name equality.
				out[i].Group = anchor
				changed = true
			}
		default:
			// Wait / Reshuffle / Structural — the caller disposes. First
			// blocked need wins; steps rewritten so far still persist.
			return out, changed, &res
		}
	}
	return out, changed, nil
}

// anchorFor is where a supply pickup shops: its persisted Group stamp when it has
// one (the pool it was widened within), else the node it names.
func anchorFor(step resolvedStep) string {
	if step.Group != "" {
		return step.Group
	}
	return step.Node
}

// heldNeedUnreachable asks whether a bin this order already holds can still be
// got. It returns nil when the bin is in turn (reachable, or behind carts sent
// orders are collecting: its robot waits its turn at the lane's spot), or when
// the hold is not the kind this applies to (a slot row, a stray whose node
// could not be resolved, a bin outside any lane), else a BuriedError
// describing the dig that would clear it. A read that fails returns an error
// and the caller keeps the hold: the opposite would release a live reservation
// on a database hiccup.
// PIN: TestComplexBurst_TwoOffBringsFromOneLane_BothSentInCartOrder (engine)
func (d *Dispatcher) heldNeedUnreachable(hb *heldReservation) (*BuriedError, error) {
	if hb.kind == reservations.KindSlot || hb.binID == 0 || hb.nodeID == 0 {
		return nil, nil
	}
	lane, err := d.db.LaneForNode(hb.nodeID)
	if err != nil {
		return nil, fmt.Errorf("resolve lane for held bin %d: %w", hb.binID, err)
	}
	if lane == nil {
		return nil, nil // not in a lane: nothing can be in front of it
	}
	inTurn, err := d.db.IsSlotInTurn(hb.nodeID)
	if err != nil {
		return nil, fmt.Errorf("is held bin %d in turn: %w", hb.binID, err)
	}
	if inTurn {
		return nil, nil
	}
	bin, err := d.db.GetBin(hb.binID)
	if err != nil || bin == nil {
		return nil, fmt.Errorf("reload held bin %d: %w", hb.binID, err)
	}
	slot, err := d.db.GetNode(hb.nodeID)
	if err != nil || slot == nil {
		return nil, fmt.Errorf("reload slot %d for held bin %d: %w", hb.nodeID, hb.binID, err)
	}
	return &BuriedError{Bin: bin, Slot: slot, LaneID: lane.ID}, nil
}

// recalcBuriedNeed treats the reserve as a plan: the order holds a bin it can
// no longer reach, so the hold is released and the need re-resolved, in that
// order (the finder is owner-blind), since another reachable bin of the
// payload beats excavating this one. Returns (true, nil) when a substitute was
// found and the step points at it; (false, reshuffle result) when there is
// none, which the caller routes to the buried-bin planner; (false, nil) when
// nothing could be done safely and the hold stands. The release is not undone
// on the dig arm: a reservation held across an excavation is a promise about
// a bin the dig may move. PIN: TestWindow4_NoSubstitute_TriggersTheDig
func (d *Dispatcher) recalcBuriedNeed(order *orders.Order, hb *heldReservation, buried *BuriedError, anchor string, step *resolvedStep) (rewritten bool, hold *SourceResult) {
	log.Printf("dispatch: complex order %d holds bin %d at %s, which is now buried — releasing the "+
		"hold and re-resolving the need (a reserve is a plan, and this one is out of date)",
		order.ID, hb.binID, hb.nodeName)

	if err := d.db.ReleaseReservation(order.ID, hb.binID); err != nil {
		// Keep the hold rather than proceed half-released: re-resolving while the
		// row still stands would let the order reserve a SECOND bin for one need.
		d.dbg("widen: order %d could not release its hold on buried bin %d (%v) — keeping it",
			order.ID, hb.binID, err)
		return false, nil
	}

	// The anchor may be a group: "is there another bin that would do" is answered
	// by the whole supermarket (the group resolver prefers accessible bins), and
	// NodeLocal keeps the plant-wide scan unreachable: a swap shops its own pool.
	if anchor != "" {
		res := d.finder.FindSourceForNeed(SourceNeed{
			SourceNode:   anchor,
			PayloadCode:  resolvedStepPayload(*step, order.PayloadCode),
			DeliveryNode: order.DeliveryNode,
			Intent:       IntentFull,
			NodeLocal:    true,
			Asker:        digAskerFor(order),
		})
		switch MapFinderOutcome(res) {
		case OutcomeFound:
			// A substitute counts only if it is a different bin and reachable: the
			// node-local tier's post-find reachability arm is empty-intent only.
			if res.Bin != nil && res.Node != nil && res.Bin.ID != hb.binID {
				if reachable, rerr := d.db.IsSlotAccessible(res.Node.ID); rerr == nil && reachable {
					log.Printf("dispatch: complex order %d re-resolved its buried need to bin %d at %s "+
						"— no dig needed", order.ID, res.Bin.ID, res.Node.Name)
					step.Node = res.Node.Name
					step.Group = anchor
					return true, nil
				}
			}
		case OutcomeReshuffle:
			// Every candidate in the anchor is buried, and the finder has already
			// worked out which one is cheapest to dig. Prefer its answer to ours:
			// it looked at the whole group, this function only at the bin the order
			// happened to be holding.
			if res.Buried != nil {
				resCopy := res
				return false, &resCopy
			}
		}
	}

	// No substitute: the bin this order needs is the buried one, so dig for it.
	return false, &SourceResult{Outcome: OutcomeReshuffle, Buried: buried}
}

// asIntent is a not-yet-sent plan with every choice made from a group put back
// to the group it was made from, so this pass makes it again
// (reResolveComplexStepsFor's group arm): acquiring is where a choice is made,
// or a slot an earlier pass chose is re-checked forever after another order
// takes its bin. A pickup widened from a concrete pool anchor goes back to that
// anchor the same way, and the supply widen re-derives it. Kept as chosen: a
// step the Edge named (no Group); a step the vacated-slot rule stamped (its own
// arm re-asks it); and a pickup at a node where the order soft-holds a bin
// (asIntentKeeping: the hold is the choice, and the owner-blind finders cannot
// see it).
func asIntent(steps []resolvedStep) []resolvedStep {
	return asIntentKeeping(steps, nil)
}

// asIntentKeeping is asIntent keeping as chosen every pickup at a node in
// heldBinNodes (the nodes the order's soft-held bins stand on).
func asIntentKeeping(steps []resolvedStep, heldBinNodes map[string]bool) []resolvedStep {
	out := make([]resolvedStep, len(steps))
	copy(out, steps)
	for i := range out {
		s := out[i]
		if s.Group == "" || s.Group == s.Node || s.Vacate != nil {
			continue
		}
		if s.Action != protocol.ActionPickup && s.Action != protocol.ActionDropoff {
			continue
		}
		if s.Action == protocol.ActionPickup && heldBinNodes[s.Node] {
			continue
		}
		out[i].Node = s.Group
	}
	return out
}
