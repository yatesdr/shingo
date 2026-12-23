package dispatch

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"slices"

	"shingo/protocol"
	"shingocore/service"
	"shingocore/store"
	binsstore "shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The reservation Allocator owns the plan-time reserve reconcile for both
// resource kinds, bin pickups and destination slots. reserveComplexPlan and
// reserveComplexSlots soft-hold a complex order's distinct source bins and
// destination slots across ticks, reconciling against what it already holds;
// the order waits (`queued`) while any distinct need is missing, and its hand
// commits the complete set to hard claims in one transaction
// (handFromComplexPlan, acquireHand). A robot does not start a job it cannot
// finish, and give-up is a person's, not a timer's. docs/reservations.md.

// Allocator reserves and confirms a complex order's resources against live state. It
// holds only what the reconcile needs — the store, the bin-manifest service, and a
// debug logger — so a future kind-agnostic Claim aggregate would be a lift from here,
// not from the whole Dispatcher.
type Allocator struct {
	db          *store.DB
	binManifest *service.BinManifestService
	// finder is the shared source seam, injected so complex sourcing resolves
	// through the SAME instance simple sourcing uses. C(i) injects it; C(ii)'s
	// widening class is its first allocator-side consumer. Compile-time
	// narrowing of the db dependency to a finder-shaped interface is the
	// deferred follow-up (27 call sites) — injection alone already pins the
	// instance identity.
	finder *SourceFinder
	dbg    func(string, ...any)
	// slotReleased is told each slot the reconcile releases (a re-made choice
	// that moved): a lane a never-dispatched store walled only through that row
	// may now admit its dweller (Dispatcher.wakeLanesOfSlots).
	slotReleased func(nodeIDs ...int64)
	// takeGroupRoom is asked, on a slot reservation conflict for a group drop,
	// whether this order may take the holder's paper by rank
	// (Dispatcher.takeGroupRoomByRank). It reports whether the slot is now held.
	takeGroupRoom func(order *orders.Order, slot *nodes.Node) bool
	// waitSay writes a waiting order's per-pass line once per wait (the
	// dispatcher's WaitLines); nil writes it through dbg on every pass.
	waitSay func(orderID int64, wait QueueWait, format string, args ...any)
}

// say writes a line a waiting order's pass repeats, once per wait (waitSay).
// wait is the one the outcome parks the order on: the caller writes it after
// the line, so the order's own row still carries the pass before's.
func (a *Allocator) say(orderID int64, wait QueueWait, format string, args ...any) {
	if a.waitSay != nil {
		a.waitSay(orderID, wait, format, args...)
		return
	}
	a.dbg(format, args...)
}

// holdingWait and outsideWait are the waits handleComplexOrder's reserveHolding
// and reserveHoldingForOutside arms write.
var (
	holdingWait = QueueWait{Code: string(protocol.QueueWaitingForMaterial), Cause: string(CauseReserveHolding)}
	outsideWait = QueueWait{Code: string(protocol.QueueWaitingForOutside), Cause: string(CauseHoldingForOutside)}
)

func newAllocator(db *store.DB, binManifest *service.BinManifestService, finder *SourceFinder, dbg func(string, ...any)) *Allocator {
	return &Allocator{db: db, binManifest: binManifest, finder: finder, dbg: dbg}
}

// reservedPickup is one TRUE-source pickup step matched to a reserved bin by the
// reconcile: the step index (recorded in order_bins.step_index), the pickup node,
// the reserved bin, and whether the reservation is already confirmed (already
// claimed by this order on a prior tick, so confirm skips the re-claim).
type reservedPickup struct {
	stepIndex int
	nodeName  string
	binID     int64
	confirmed bool
}

// reserveOutcome is the closed disposition of a reserve attempt.
type reserveOutcome int

const (
	// reserveComplete — every distinct need is reserved; go confirm + dispatch.
	reserveComplete reserveOutcome = iota
	// reserveHolding — a need is still missing but its source is sourceable
	// eventually (bins present-but-taken, or a node that may be restocked/relayed
	// into) — hold the partials and retry (demand is operator-driven, so a
	// sourceable need is worth waiting for).
	reserveHolding
	// reserveHoldingForOutside — reserveHolding whose cause is a position the
	// cell depends on: a carrier is coming to the vacant position a pickup names
	// (missPickup), or the carrier standing there is named by a live move taking
	// it away (reservePickup while the move has not claimed it; missPickup once
	// it has, or when Core's filter never returns the carrier), or is one the
	// pair cannot take and Core asked to have taken home (askFedPosition).
	// Rendered as waiting_for_outside, and never moot: it is demand.
	reserveHoldingForOutside
	// reserveMoot — the order reserved NOTHING and every missing need's node is
	// genuinely empty (no bins). This is the old "no_source_bin" case (e.g. a swap
	// evac whose line bin was removed to quality hold before dispatch): the work is
	// void, so skip it (Edge's HandleOrderSkipped advances the linked changeover
	// task) rather than hold forever. A moot evac is not "demand," so the
	// operator-driven hold-and-retry does not apply.
	reserveMoot
)

// heldReservation is a reservation the order already holds, resolved so the
// reconcile can match it to a need by DATA. A bin row carries its bin's current
// node + empty-status; a slot row carries the reserved node directly.
type heldReservation struct {
	kind      reservations.Kind
	binID     int64  // bin rows: the reserved bin
	nodeID    int64  // slot rows: the reserved node
	nodeName  string // bin: the bin's current node name; slot: the reserved node's name
	empty     bool   // bin rows only
	confirmed bool
	used      bool
}

// slotNeed is one dropoff step that needs a destination slot reservation: a
// storage dropoff, or a dropoff its author declared exclusive (a staging
// node, which Core cannot recognise structurally — see slotNeedsOver). group is
// the NGRP origin ("" for a fixed-concrete dropoff), used to revert-and-re-resolve
// a fungible slot on conflict; a declared staging dropoff carries none, because
// there is no group of interchangeable staging nodes to re-resolve within, so it
// takes the hold-and-retry arm rather than the revert arm.
type slotNeed struct {
	stepIndex int
	nodeName  string
	group     string
}

// slotNeedsOver returns the dropoff nodes an order must reserve, in step order:
// storage dropoffs, by the plain path's rule (isStorageDropoff,
// storageDropoffOf: a STOR node, or a child of a LANE or an NGRP), plus any
// dropoff its author declared exclusive (protocol.ComplexOrderStep.ExclusiveSlot).
// Staging is reserved by the declaration, not a wider predicate: Core cannot
// tell a staging station from a LINE node (one node type, the staging role
// lives in the Edge cell config), and gating LINE nodes deadlocks (see
// reserveComplexDestination). It asks r the storage question: a complex
// attempt's read of its plan (attemptNodes).
// PIN: TestComplexDropOnAStandaloneStorNodeIsHeldAsAPlainDropThereIs
func (a *Allocator) slotNeedsOver(r nodeReads, steps []resolvedStep) []slotNeed {
	var out []slotNeed
	for i := range steps {
		s := steps[i]
		if s.Action != protocol.ActionDropoff || s.Node == "" {
			continue
		}
		if !s.ExclusiveSlot && !isStorageDropoff(r, s.Node) {
			continue
		}
		out = append(out, slotNeed{stepIndex: i, nodeName: s.Node, group: s.Group})
	}
	return out
}

// heldReservations is the order's own holds, resolved for matching to its needs.
func (a *Allocator) heldReservations(orderID int64) ([]*heldReservation, error) {
	rows, err := a.db.ListReservationsByOrder(orderID)
	if err != nil {
		return nil, fmt.Errorf("list reservations for order %d: %w", orderID, err)
	}
	return a.resolveHeldReservations(rows), nil
}

// letGoOfStrays lets go of every bin the order holds that no pickup of steps
// would take where it stands.
func (a *Allocator) letGoOfStrays(order *orders.Order, steps []resolvedStep) error {
	held, err := a.heldReservations(order.ID)
	if err != nil {
		return err
	}
	for _, pk := range complexPickups(steps, order.ProcessNode) {
		if hb := matchHeldToNeed(held, pk.step, pk.kind); hb != nil {
			hb.used = true
		}
	}
	a.letGoOf(order.ID, held)
	return nil
}

// letGoOf releases the held bins no pickup used.
func (a *Allocator) letGoOf(orderID int64, held []*heldReservation) {
	for _, hb := range held {
		if hb.used || hb.kind == reservations.KindSlot {
			continue
		}
		if hb.confirmed {
			// Claim + reservation together (a re-resolution abandoned a confirmed
			// source before dispatch — rare, but keep them coupled).
			if rerr := a.db.ReleaseClaimForBin(hb.binID, orderID); rerr != nil {
				log.Printf("dispatch: reservation-release failed (reconcile stray bin-claim) order=%d bin=%d: %v", orderID, hb.binID, rerr)
			}
		} else if rerr := a.db.ReleaseReservation(orderID, hb.binID); rerr != nil {
			log.Printf("dispatch: reservation-release failed (reconcile stray bin) order=%d bin=%d: %v", orderID, hb.binID, rerr)
		}
	}
}

// logReserveMiss names a reserve miss, which the caller's "holding N
// partial(s)" does not: an empty node needs material, a node with bins needs
// whoever holds them to finish.
func (a *Allocator) logReserveMiss(order *orders.Order, stepIndex int, node string, nodeHadBins bool) {
	if nodeHadBins {
		a.say(order.ID, holdingWait, "reserve miss: order %d step %d at %s — bins present but none available (claimed/reserved/locked elsewhere)",
			order.ID, stepIndex, node)
		return
	}
	a.say(order.ID, holdingWait, "reserve miss: order %d step %d at %s — no bins at node", order.ID, stepIndex, node)
}

// reserveComplexPlan reconciles the order's held reservations against its
// distinct source needs (the relay rule) and returns the per-need bin
// assignment and whether every distinct need is covered:
//   - keep: a held bin still matching a need, reused, no re-Acquire;
//   - acquire: a fresh available bin for an unmatched need;
//   - release: a held bin matching no current need (coupled if confirmed).
//
// It is owner-aware: it matches the order's own holds by (node, empty-status),
// not through the owner-blind BinUnavailableReason, since re-Acquiring an own
// hold conflicts on its own row (reservations.Acquire). It takes no claim.
func (a *Allocator) reserveComplexPlan(order *orders.Order, plan *ComplexPlan, r nodeReads) (assigned []reservedPickup, outcome reserveOutcome, err error) {
	pickups := complexPickups(plan.ResolvedSteps, order.ProcessNode)

	held, err := a.heldReservations(order.ID)
	if err != nil {
		return nil, reserveHolding, err
	}

	missing := 0
	anyMissWithBins := false // a missing need whose node had bins (present-but-taken → sourceable)
	// lineBinGone: the pickup at the line node, the bin this leg exists to
	// remove, is missing and its node holds nothing: the one need whose
	// absence voids the work rather than delays it (the moot case below).
	lineBinGone := false
	holdForOutside := false // a pickup holds for the carrier at a dependent position
	// tally books one pickup's answer.
	tally := func(pk pickupNeed, nodeHadBins bool, got *reservedPickup, out reserveOutcome) {
		if got != nil {
			assigned = append(assigned, *got)
		}
		if out == reserveComplete {
			return
		}
		if out == reserveHoldingForOutside {
			holdForOutside = true
		}
		missing++
		if nodeHadBins {
			anyMissWithBins = true // bins present but unavailable — sourceable eventually
		} else if pk.kind == pickupRemoval {
			// The line position this leg came to clear is EMPTY. Not "taken by
			// someone", not "not staged yet" — nothing is there.
			lineBinGone = true
		}
	}
	var misses []missedPickup
	for _, pk := range pickups {
		// 1. Reuse a held bin that already satisfies this pickup (same node, same
		//    empty-status). Owner-aware — does not go through BinUnavailableReason.
		if hb := matchHeldToNeed(held, pk.step, pk.kind); hb != nil {
			hb.used = true
			assigned = append(assigned, reservedPickup{
				stepIndex: pk.stepIndex, nodeName: pk.step.Node, binID: hb.binID, confirmed: hb.confirmed,
			})
			continue
		}
		// 2. Acquire a fresh available bin at the node (owner-blind is right
		// here: it skips every reserved bin, ours included). The step's payload
		// wins, as it does for node resolution (plan.StepPayload): a changeover
		// carries the FROM payload while its refill leg carries the TO payload on
		// the step. A removal binds by node (findAvailableForNeed).
		bin, nodeHadBins, ferr := a.findAvailableForNeed(pk, resolvedStepPayload(pk.step, order.PayloadCode), r)
		if ferr != nil {
			return nil, reserveHolding, ferr
		}
		// 3. The pickup found a bin (reservePickup), or it missed and is answered
		//    after every find (missPickup, below).
		if bin == nil {
			misses = append(misses, missedPickup{pk: pk, nodeHadBins: nodeHadBins})
			continue
		}
		got, out, perr := a.reservePickup(order, pk, bin)
		if perr != nil {
			return nil, reserveHolding, perr
		}
		tally(pk, nodeHadBins, got, out)
	}
	// 4. Release held bins not matched to any current need, before the misses are
	//    answered: one of them may be the bin an earlier run fetched for a bare
	//    position, and the finder passes over a held bin, the order's own too.
	//    Slot rows are reconciled (and released) by reserveComplexSlots.
	//    PIN: TestElseFrom_ABareBackIsFetchedForOnEveryFloor
	a.letGoOf(order.ID, held)

	// 5. Misses are answered after every find: a vacant position's fallback
	//    (reanchorVacantPickup) would otherwise take the carrier the leg's own
	//    refill of that position is resolved to, and the pair holds for good.
	for _, m := range misses {
		got, out, perr := a.missPickup(order, plan, m.pk, m.nodeHadBins, r)
		if perr != nil {
			return nil, reserveHolding, perr
		}
		tally(m.pk, m.nodeHadBins, got, out)
	}
	// Back in step order, as the confirm reads them (recordClaimedBins writes the
	// order's rows from them).
	slices.SortFunc(assigned, func(x, y reservedPickup) int { return cmp.Compare(x.stepIndex, y.stepIndex) })

	switch {
	case missing == 0:
		return assigned, reserveComplete, nil
	case holdForOutside:
		return assigned, reserveHoldingForOutside, nil
	case lineBinGone && legTakesLineBin(plan.ResolvedSteps, order.ProcessNode):
		// An evac whose line bin is gone is moot even while it holds its
		// replacement carrier and slot: the len(assigned) == 0 test below cannot
		// see it, and holding would wait for a bin only its index sibling can
		// deliver. legTakesLineBin narrows it to a pure evac (the death rule's
		// predicate, swap_peer.go). Skip releases the partials.
		// PIN: TestReserve_EvacHoldingItsReplacementIsMootWhenTheLineBinIsGone
		return assigned, reserveMoot, nil
	case len(assigned) == 0 && !anyMissWithBins:
		// Reserved nothing and every missing need's node is empty: the work is
		// moot, except a leg that brings the line a bin. Its source not yet
		// stocked is demand, which waits for material and is not deleted.
		// PIN: TestReserveFillerLegWithEmptySourceHoldsNotMoot
		brings, err := a.bringsLineBin(order, plan.ResolvedSteps, misses)
		if err != nil || brings {
			return assigned, reserveHolding, err
		}
		return assigned, reserveMoot, nil
	default:
		return assigned, reserveHolding, nil
	}
}

// bringsLineBin reports whether a leg whose pickups missed brings its line a
// bin: it sets one down on the line and lifts none there (legPlacesLineBin), or
// a missed pickup's bin goes next to another of the line's positions, as an
// index line's refill of its back does. False for an order with no ProcessNode.
func (a *Allocator) bringsLineBin(order *orders.Order, steps []resolvedStep, misses []missedPickup) (bool, error) {
	if order.ProcessNode == "" || legPlacesLineBin(steps, order.ProcessNode) {
		return order.ProcessNode != "", nil
	}
	for _, m := range misses {
		if m.pk.kind == pickupRemoval || m.pk.setDown == "" || m.pk.setDown == order.ProcessNode {
			continue
		}
		at, err := a.db.IsLinePosition(m.pk.setDown)
		if err != nil || at {
			return at, err
		}
	}
	return false, nil
}

// reservePickup reserves the bin findAvailableForNeed found for one pickup: the
// reservation and the audits that say what was bound. reserveComplete with the
// reservation; reserveHolding when another order took the bin between the find
// and the acquire (retry next tick). A bin another order is for is not found:
// every order for one carrier holds it softly from its issue (Need.Cart), and
// a pair whose index leg wants it holds for outside material (missPickup,
// LiveNamedMoveOff).
func (a *Allocator) reservePickup(order *orders.Order, pk pickupNeed, bin *binsstore.Bin) (*reservedPickup, reserveOutcome, error) {
	aerr := a.binManifest.ReserveForDispatch(bin.ID, order.ID)
	if errors.Is(aerr, reservations.ErrReservationConflict) {
		// The bin exists, another order holds it — retry next tick.
		a.dbg("reserve miss: order %d step %d at %s — bin %d taken by another order between find and acquire",
			order.ID, pk.stepIndex, pk.step.Node, bin.ID)
		return nil, reserveHolding, nil
	}
	if aerr != nil {
		return nil, reserveHolding, fmt.Errorf("reserve order=%d bin=%d: %w", order.ID, bin.ID, aerr)
	}
	// A removal that binds a bin whose payload differs from the order's tag is
	// surfaced: binding it is right (the evac clears what is resident), the
	// mismatch is an anomaly. Proceed and alert; never fail the order, never
	// rewrite the bin.
	if pk.kind == pickupRemoval && bin.PayloadCode != "" && order.PayloadCode != "" && bin.PayloadCode != order.PayloadCode {
		log.Printf("dispatch: order %d evac at %s binds off-payload bin %d (bin=%q order=%q) — proceeding, surfacing mismatch",
			order.ID, pk.step.Node, bin.ID, bin.PayloadCode, order.PayloadCode)
		a.db.AppendAudit("bin", bin.ID, "evac_payload_mismatch", "",
			fmt.Sprintf("complex order %d evac at %s bound resident bin payload %q (order tag %q) — mismatch surfaced, evac proceeds",
				order.ID, pk.step.Node, bin.PayloadCode, order.PayloadCode), "system")
	}
	a.db.AppendAudit("bin", bin.ID, "reserved", "",
		fmt.Sprintf("complex order %d reserve at %s", order.ID, pk.step.Node), "system")
	return &reservedPickup{stepIndex: pk.stepIndex, nodeName: pk.step.Node, binID: bin.ID}, reserveComplete, nil
}

// missPickup answers a pickup that found no bin: a relay target skipped (not
// a miss), a vacant dependent pickup held for the carrier coming to it or
// re-anchored to its claim's inbound source (reserved there), or a miss,
// logged. reserveComplete for a skip or a re-anchor, reserveHoldingForOutside
// for a carrier coming, reserveHolding for a miss, with plan.InTheWay set when
// a wrong carrier on a fed position is why; the caller tallies the miss against
// the node.
// PIN: TestFedPosition_AWrongBinGoesHomeAndThePairGoes (engine)
// PIN: TestFedPosition_NoTakeHomeAnywhereElse (engine)
func (a *Allocator) missPickup(order *orders.Order, plan *ComplexPlan, pk pickupNeed, nodeHadBins bool,
	r nodeReads) (*reservedPickup, reserveOutcome, error) {
	// Relay rule: a potential relay (an earlier dropoff at N) at a node empty
	// at this step (binsAtStep, the question the destination gate and the slot
	// claim ask) is the relay target, not a miss. A node with bins at this step
	// whose find returned nothing is a genuine miss.
	if pk.potentialRelay {
		remaining, _, oerr := a.binsAtStep(r, order, plan.ResolvedSteps, pk.stepIndex, pk.step.Node)
		if oerr != nil {
			return nil, reserveHolding, oerr
		}
		if len(remaining) == 0 {
			return nil, reserveComplete, nil
		}
	}
	// A pickup at a node holding no bins, that is not a removal or relay
	// target and names no bin, is fetched from where its step says (elseFrom).
	// Nothing is read on a pass with no such pickup.
	if !nodeHadBins && pk.kind != pickupRemoval && !pk.potentialRelay && pk.step.BinID == 0 {
		if src, fetch := a.elseFrom(order, pk.step); src != "" {
			// A CARRIER COMING TO THE POSITION IS WAITED FOR, not fetched a
			// second time: Robot 3's trip, a SEND BACK pull, a previous pair's refill
			// still travelling (store CarrierComingTo, the one statement; the
			// asking leg and its partner are not counted, so a pair never waits
			// on its own refill).
			coming, err := a.db.CarrierComingTo(pk.step.Node, order)
			if err != nil {
				return nil, reserveHolding, err
			}
			if coming {
				a.dbg("reserve: order %d pickup at %s holds: a carrier is coming to it", order.ID, pk.step.Node)
				return nil, reserveHoldingForOutside, nil
			}
			if fetch {
				if got := a.reanchorVacantPickup(order, plan, pk.stepIndex, src); got != nil {
					return got, reserveComplete, nil
				}
			}
		}
	}
	// A carrier being taken off such a pickup's node is waited for as outside
	// material: the pair holds on waiting_for_outside from the move's issue to
	// its lift. With no such move the pickup is named, for the dispatcher to
	// ask the bin's take-home (ComplexPlan.InTheWay).
	if nodeHadBins && pk.kind != pickupRemoval && !pk.potentialRelay && pk.step.BinID == 0 {
		if src, fetch := a.elseFrom(order, pk.step); src != "" {
			lifting, err := a.db.LiveNamedMoveOff(pk.step.Node, order.ID)
			if err != nil {
				return nil, reserveHolding, err
			}
			if lifting {
				a.say(order.ID, outsideWait, "reserve: order %d pickup at %s holds: the carrier there is being taken away", order.ID, pk.step.Node)
				return nil, reserveHoldingForOutside, nil
			}
			if fetch {
				plan.InTheWay = &pk
				return nil, reserveHolding, nil
			}
		}
	}
	a.logReserveMiss(order, pk.stepIndex, pk.step.Node, nodeHadBins)
	return nil, reserveHolding, nil
}

// elseFrom is where a pickup's bin comes from when its own node holds none it
// can take: what the step names (protocol.ComplexOrderStep.ElseFrom). fetch is
// that Core may fetch it from there, and may take a wrong bin off the node.
// Blank for a pickup that waits at its node.
//
// An Edge that does not send ElseFrom is answered from what its plant's claims
// say of the line (dependentSource), and then only a steady swap's leg is
// fetched for: an order with no origin, or a changeover's, waits as it did.
// EXPIRY: when protocol.ComplexOrderStep.ElseFrom is gone
func (a *Allocator) elseFrom(order *orders.Order, step resolvedStep) (src string, fetch bool) {
	if a.finder == nil || step.ElseFrom == step.Node {
		return "", false
	}
	if step.ElseFrom != "" {
		return step.ElseFrom, true
	}
	src, kind := a.dependentSource(order, step)
	return src, kind != "" && kind != protocol.EpisodeKindChangeover
}

// dependentSource is where a pickup's claim draws from, when the pickup's node
// is the outside position of a fed claim active at the order's process node, and
// the kind of the order's episode (store FedInboundSource: the shape, the source
// and the kind in one statement, so a sequential partner never qualifies). Blank
// for any other node, a claim that names no source, a pickup already at its
// source, or a read that failed (logged; the next pass asks again). The kind is
// blank for an order with no origin or one whose episode Core does not hold. For
// an Edge that names no ElseFrom alone.
func (a *Allocator) dependentSource(order *orders.Order, step resolvedStep) (src, kind string) {
	if order.ProcessNode == "" {
		return "", ""
	}
	src, kind, err := a.db.FedInboundSource(order.StationUID, order.ProcessNode, step.Node, order.OriginID)
	if err != nil {
		a.dbg("reserve: order %d vacant pickup at %s: read its claim's inbound source: %v", order.ID, step.Node, err)
		return "", ""
	}
	if src == step.Node {
		return "", ""
	}
	return src, kind
}

// reanchorVacantPickup fetches the carrier a vacant pickup names from src
// (elseFrom): one pick, one reservation, an empty for an Empty-flagged pickup,
// else a full of the step's part. On a find the step moves to the carrier's node
// for this pass (plan.MoveLift): a pass that sends no robot leaves the order
// stored as sent, so the next starts from the position again. Nil when nothing
// is found or another order took the carrier.
// PIN: TestVacantPickup_PickupsTheFallbackLeavesAlone
// PIN: TestVacantPickup_ARefusedPairStartsFromTheBackAgain
func (a *Allocator) reanchorVacantPickup(order *orders.Order, cp *ComplexPlan, stepIndex int, src string) *reservedPickup {
	step := cp.ResolvedSteps[stepIndex]
	intent := IntentFull
	if step.Empty {
		intent = IntentEmpty
	}
	// Asked for the order's dig and for no order's reservations: a bin this order
	// already holds for its own refill is taken, as a stranger's is.
	// PIN: TestVacantPickup_TheRefillFromTheSameSourceKeepsItsCarrier
	asker := domain.DigAsker{LaneOwner: digAskerFor(order).LaneOwner}
	res := a.finder.FindSourceForNeed(SourceNeed{
		SourceNode:  src,
		PayloadCode: resolvedStepPayload(step, order.PayloadCode),
		ProcessNode: order.ProcessNode,
		SetDownNode: nextDropoffResolved(cp.ResolvedSteps, stepIndex+1),
		Intent:      intent,
		Asker:       asker,
	})
	if MapFinderOutcome(res) != OutcomeFound || res.Bin == nil || res.Node == nil {
		a.dbg("reserve: order %d vacant pickup at %s: nothing at its inbound source %s", order.ID, step.Node, src)
		return nil
	}
	if err := a.binManifest.ReserveForDispatch(res.Bin.ID, order.ID); err != nil {
		a.dbg("reserve: order %d vacant pickup: carrier %d at %s taken first: %v", order.ID, res.Bin.ID, res.Node.Name, err)
		return nil
	}
	a.dbg("reserve: order %d vacant pickup at %s re-anchored to carrier %d at %s (inbound source %s)",
		order.ID, step.Node, res.Bin.ID, res.Node.Name, src)
	a.db.AppendAudit("bin", res.Bin.ID, "reserved", "",
		fmt.Sprintf("complex order %d reserve at %s (its position %s was vacant)", order.ID, res.Node.Name, step.Node), "system")
	cp.ResolvedSteps = plan.MoveLift(cp.ResolvedSteps, stepIndex, res.Node.Name)
	return &reservedPickup{stepIndex: stepIndex, nodeName: res.Node.Name, binID: res.Bin.ID}
}

// reserveComplexSlots is the destination-slot reconcile: an incomplete order
// holds its slots as revocable reservations across ticks. It runs before the
// bin reserve, so a relay or declared staging slot is held before the bin leg
// reads its emptiness. Per slot need it keeps a held reservation (matched by
// node) or acquires one; on conflict a fungible NGRP dropoff reverts to its
// group to re-resolve next tick and a fixed concrete one holds and retries.
// Held slots matching no need are released. reserveComplete iff every slot
// need is reserved. r answers the steps' nodes (attemptNodes, or the store).
func (a *Allocator) reserveComplexSlots(order *orders.Order, resolvedSteps []resolvedStep, r nodeReads) (reserveOutcome, error) {
	needs := a.slotNeedsOver(r, resolvedSteps)

	rows, err := a.db.ListReservationsByOrder(order.ID)
	if err != nil {
		return reserveHolding, fmt.Errorf("list reservations (slots) for order %d: %w", order.ID, err)
	}
	held := a.resolveHeldReservations(rows)

	missing := 0
	reverted := false
	for _, sn := range needs {
		// 1. Reuse a held slot reservation on this node (owner-aware — re-Acquiring
		//    would self-conflict on the per-node slot index).
		if hs := matchHeldSlot(held, sn.nodeName); hs != nil {
			hs.used = true
			continue
		}
		// 2. Acquire a fresh slot reservation.
		node, gerr := r.GetNodeByDotName(sn.nodeName)
		if gerr != nil || node == nil {
			missing++ // node unresolvable → hold and retry
			continue
		}
		// A group drop's row is paper: the same pending row, tagged groupRoom,
		// so a rank or a committed robot may take it.
		reserve := a.db.ReserveSlot
		if sn.group != "" {
			reserve = a.db.ReserveGroupRoom
		}
		aerr := reserve(node.ID, order.ID)
		if errors.Is(aerr, reservations.ErrReservationConflict) && sn.group != "" &&
			a.takeGroupRoom != nil && a.takeGroupRoom(order, node) {
			// TAKEN BY RANK. The chooser offered this slot because its holder's
			// paper is an outranked, never-sent plan's (plan.Planner.ChooseDrop);
			// the take re-checked that under lock, told the holder, and reserved
			// the slot for this order.
			a.db.AppendAudit("node", node.ID, "slot_reserved", "",
				fmt.Sprintf("complex order %d took the paper at %s by rank", order.ID, sn.nodeName), "system")
			continue
		}
		if errors.Is(aerr, reservations.ErrReservationConflict) {
			missing++
			if sn.group != "" {
				// Fungible NGRP dropoff — revert to the group so reResolveComplexStepsFor
				// re-picks a free slot next tick (the escape valve). A fixed-concrete
				// dropoff (group=="") just holds and retries.
				resolvedSteps[sn.stepIndex].Node = sn.group
				resolvedSteps[sn.stepIndex].Vacate = nil // the stamp named the slot just given up
				reverted = true
			}
			continue
		}
		if aerr != nil {
			return reserveHolding, fmt.Errorf("reserve slot order=%d node=%s: %w", order.ID, sn.nodeName, aerr)
		}
		a.db.AppendAudit("node", node.ID, "slot_reserved", "",
			fmt.Sprintf("complex order %d slot reserve at %s", order.ID, sn.nodeName), "system")
	}

	// Release held slots no longer matching any need (a re-resolution moved a
	// dropoff) — coupled if confirmed, plain if pending; the slot dual of the bin
	// release in reserveComplexPlan.
	for _, hb := range held {
		if hb.used || hb.kind != reservations.KindSlot {
			continue
		}
		if hb.confirmed {
			if rerr := a.db.ReleaseSlotClaim(hb.nodeID, order.ID); rerr != nil {
				log.Printf("dispatch: reservation-release failed (reconcile stray slot-claim) order=%d node=%d: %v", order.ID, hb.nodeID, rerr)
			}
		} else if rerr := a.db.ReleaseSlotReservation(hb.nodeID, order.ID); rerr != nil {
			log.Printf("dispatch: reservation-release failed (reconcile stray slot) order=%d node=%d: %v", order.ID, hb.nodeID, rerr)
			continue
		}
		if a.slotReleased != nil {
			a.slotReleased(hb.nodeID)
		}
	}

	// Persist the fungible reverts so the next tick re-resolves them. The
	// carts' rows move back with the plan (waitingPlan), since resolvedSteps
	// lacks the waits a refused create spliced in. A revert that is not written
	// (refused: the stored plan changed since the pass read it) is given up:
	// the order holds this pass and the next one reads the plan again.
	if reverted {
		sent, rows := waitingPlan(order, resolvedSteps)
		if uErr := storePlan(a.db, order, sent, planWrite{bins: rows}); uErr != nil {
			log.Printf("dispatch: complex order %d: the slot revert is not written this pass: %v", order.ID, uErr)
		}
	}

	if missing == 0 {
		return reserveComplete, nil
	}
	return reserveHolding, nil
}

// resolveHeldReservations loads each held reservation's bin and current node so
// the reconcile can match by (node, empty-status). A bin sits at its source node
// until the order dispatches; an unresolvable one is left with an empty node so it
// matches nothing and gets released as a stray.
func (a *Allocator) resolveHeldReservations(rows []reservations.Reservation) []*heldReservation {
	out := make([]*heldReservation, 0, len(rows))
	for _, r := range rows {
		hb := &heldReservation{kind: r.Kind, confirmed: r.State == reservations.StateConfirmed}
		// A lookup error degrades the hold to a stray (empty nodeName → matches no
		// need → released) rather than crashing the reconcile — but log it, so a
		// transient DB blip that silently drops a held resource is diagnosable and
		// not mistaken for a legitimate re-resolution.
		switch r.Kind {
		case reservations.KindSlot:
			// A slot row matches a need by node directly. The node's name comes
			// with the row (reservations.ListByOrder joins it on node_id).
			// PIN: TestResolveHeldReservations_AgreesWithTheRowsOneAtATime
			hb.nodeID = r.NodeID
			hb.nodeName = r.NodeName
		default: // bin
			hb.binID = r.BinID
			b, err := a.db.GetBin(r.BinID)
			if err != nil {
				log.Printf("dispatch: resolveHeld bin=%d lookup failed: %v (degrading to stray)", r.BinID, err)
			} else if b != nil {
				hb.empty = b.PayloadCode == ""
				if b.NodeID != nil {
					// nodeID is carried for bin rows too: the reachability re-check
					// asks whether the held bin's node is still gettable. The name
					// is the bin read's own (bins.BinFromClause joins the node).
					// PIN: TestResolveHeldReservations_AgreesWithTheRowsOneAtATime
					hb.nodeID = *b.NodeID
					hb.nodeName = b.NodeName
				}
			}
		}
		out = append(out, hb)
	}
	// Watch item: the bin (node, empty-status) match key rests on the
	// one-bin-per-node occupancy invariant. If two held BIN holds resolve to the same
	// (node, empty), the key is ambiguous — log it (debug) so a violation is visible.
	seen := make(map[string]bool, len(out))
	for _, hb := range out {
		if hb.kind == reservations.KindSlot || hb.nodeName == "" {
			continue
		}
		k := fmt.Sprintf("%s|%t", hb.nodeName, hb.empty)
		if seen[k] {
			a.dbg("reserve: WARNING two held bin reservations resolve to the same (node=%s, empty=%t) — occupancy invariant violated", hb.nodeName, hb.empty)
		}
		seen[k] = true
	}
	return out
}

// matchHeldToNeed returns the unused held bin that satisfies the need: one at
// the same node that findAvailableForNeed would have acquired for it. Owner-aware
// (the held bin is the order's own). Skips slot rows (the slot reconcile matches
// those).
//
// Same empty-status first. Failing that, by what the pickup is (kind):
//   - a removal keeps an EMPTY bin held at its node: it clears whatever is
//     resident, so a key that demanded equal empty-status read the order's own
//     hold as somebody else's, every pass;
//   - an empty leg keeps a held bin that is not empty: the acquire rule takes
//     a PARTIAL of the part being made, to finish it (partialToFinishAt), and
//     reading it as somebody else's dropped the order's hold on it every pass
//     and left the order pointing at a bin it no longer held;
//   - a part supply keeps none: the acquire rule takes stock of its part and
//     never an empty for it (rule 5), so an empty held at its node is a stray,
//     released by the reconcile (TestReserveReconcile_AStockPickupKeepsNoHeldEmpty).
func matchHeldToNeed(held []*heldReservation, step resolvedStep, kind pickupKind) *heldReservation {
	var kept *heldReservation
	for _, hb := range held {
		if hb.used || hb.kind == reservations.KindSlot || hb.nodeName == "" || hb.nodeName != step.Node {
			continue
		}
		if step.BinID != 0 { // the bin it names, or none
			if hb.binID == step.BinID {
				return hb
			}
			continue
		}
		if hb.empty == step.Empty {
			return hb
		}
		if kept == nil && kind != pickupPartSupply {
			kept = hb
		}
	}
	return kept
}

// matchHeldSlot returns the first unused held SLOT reservation on nodeName —
// owner-aware (the held slot is the order's own; re-Acquiring it would self-conflict
// on the per-node slot index, the same landmine documented on reservations.Acquire).
func matchHeldSlot(held []*heldReservation, nodeName string) *heldReservation {
	for _, hb := range held {
		if hb.used || hb.kind != reservations.KindSlot || hb.nodeName == "" {
			continue
		}
		if hb.nodeName == nodeName {
			return hb
		}
	}
	return nil
}

// isRemovalPickup reports whether a complex pickup is the evac of the order's
// own line position: a pickup at its process node. It binds by node, not by
// the order's payload tag, since the resident bin's style can differ from the
// node's active style (a stale leftover). A pickup at any other node stays
// payload-filtered.
func isRemovalPickup(step resolvedStep, processNode string) bool {
	return processNode != "" && step.Action == protocol.ActionPickup && step.Node == processNode
}

// findAvailableForNeed returns the first unreserved, claimable bin at the
// need's node that answers what the step names: a removal binds any resident
// bin; an empty leg an empty carrier of a type the step's part may ride; a
// part supply stock of its part (binresolver.StockOnly). nil when none is
// available yet. nodeHadBins reports whether the node held any bins before the
// filter, which tells a moot empty node from bins present but taken. It reads
// live occupancy, so the reserve must run under the scanner's scanMu
// (Scanner.RunOnce); a call from an unserialized path could misclassify.
func (a *Allocator) findAvailableForNeed(pk pickupNeed, payloadCode string, r nodeReads) (bin *binsstore.Bin, nodeHadBins bool, err error) {
	step := pk.step
	node, err := r.GetNodeByDotName(step.Node)
	if err != nil || node == nil {
		return nil, false, nil // node unresolvable → treat as empty (miss), retry next tick
	}
	bins, err := a.db.ListBinsByNode(node.ID)
	if err != nil {
		return nil, false, fmt.Errorf("list bins at %s: %w", step.Node, err)
	}
	nodeHadBins = len(bins) > 0
	// A SWITCHED-OFF NODE IS DEAD TO AUTOMATION (helpers.NodeEnabledSQL), and a
	// complex order's pickup is automation whatever it lifts, a removal
	// included: nothing there is bound, and the node reads as holding bins that
	// are not available, so the reserve holds and retries (TestRule6_
	// OneAvailabilityTable, allocator_*). The node row is the one read above.
	if !node.Enabled {
		return nil, nodeHadBins, nil
	}
	bin, err = a.binForNeed(pk, payloadCode, bins)
	return bin, nodeHadBins, err
}

// binForNeed is findAvailableForNeed's choice among the bins standing at the
// need's node.
func (a *Allocator) binForNeed(pk pickupNeed, payloadCode string, bins []*binsstore.Bin) (*binsstore.Bin, error) {
	step := pk.step
	candidates := bins
	claimPayload := payloadCode
	switch {
	case step.BinID != 0:
		// The pickup names its bin (an operator's pick): that one, or none.
		candidates = nil
		for _, b := range bins {
			if b.ID == step.BinID {
				candidates = append(candidates, b)
				claimPayload = b.PayloadCode
			}
		}
	case pk.kind == pickupRemoval:
		// Evac/removal: clear whatever bin is resident, whatever its payload;
		// account by the bin's real payload downstream.
		claimPayload = ""
	case pk.kind == pickupEmptySupply:
		// A carrier to fill can be a partial of the part being made, when the
		// part has a partial home: finishing it comes before a fresh empty, at
		// this node as at the finder's (tier 2b), which may have sent the step
		// here for it.
		if pb, perr := a.partialToFinishAt(bins, payloadCode); perr != nil {
			return nil, perr
		} else if pb != nil {
			return pb, nil
		}
		// Empty pickup leg: an empty carrier, tops & bottoms only where it may
		// be bound (binresolver.BindableEmpties), of a type the step's own part
		// may ride when the step names one; naming none, any type.
		candidates = binresolver.EmptyBinsOnly(bins)
		if binresolver.AnyTopsAndBottoms(candidates) {
			at, berr := a.bindAt(pk, payloadCode)
			if berr != nil {
				return nil, berr
			}
			candidates = binresolver.BindableEmpties(candidates, at)
		}
		claimPayload = step.PayloadCode
	case pk.kind == pickupPartSupply:
		// A part supply: stock of its part, nothing else (rule 5). An unstamped
		// empty is no stock, though it is no payload mismatch either.
		candidates = binresolver.StockOnly(bins, payloadCode)
	}
	// The carrier rule for the part being fetched, read once per node. A
	// removal and a part-less empty leg get the zero rule (no query); nothing
	// is read for a node with no candidates.
	var binTypes domain.BinTypeRule
	if len(candidates) > 0 {
		var err error
		if binTypes, err = a.db.LoadBinTypeRule(claimPayload); err != nil {
			return nil, fmt.Errorf("load bin-type rule for %q at %s: %w", claimPayload, step.Node, err)
		}
	}
	for _, b := range candidates {
		// A PART SUPPLY TAKES STOCK OF ITS PART, and a carrier on quality hold is
		// none: the sourcing rule's hold arm (helpers.BinNotOnQualityHoldSQL), as
		// the group scan and tier 4 ask it. Not a removal (it clears the line
		// whatever stands there) and not a pickup naming its bin (a person's pick,
		// which the hold does not outrank, as a move's does not at tier 4).
		if pk.kind == pickupPartSupply && step.BinID == 0 && b.QualityHold {
			continue
		}
		if BinUnavailableReason(b, claimPayload, binTypes) == "" {
			return b, nil
		}
	}
	return nil, nil
}

// bindAt is what the bind knows of where an empty pickup lifts, read only when
// tops & bottoms stands there, once, outside the candidate loop: whether the
// step's node is a claim's own position (one statement, bins.IsLinePosition),
// and only when it is not, the height its carrier is wanted at where it is set
// down (one statement, GetSetDownNode). At most two statements, and none on a
// pickup with no tops & bottoms to judge.
func (a *Allocator) bindAt(pk pickupNeed, payloadCode string) (binresolver.BindAt, error) {
	line, err := a.db.IsLinePosition(pk.step.Node)
	if err != nil {
		return binresolver.BindAt{}, fmt.Errorf("is %s a line position: %w", pk.step.Node, err)
	}
	if line || pk.setDown == "" {
		return binresolver.BindAt{LinePosition: line}, nil
	}
	_, h, err := a.db.GetSetDownNode(pk.setDown, payloadCode)
	if err != nil {
		return binresolver.BindAt{}, fmt.Errorf("the height wanted at %s: %w", pk.setDown, err)
	}
	return binresolver.BindAt{SetDown: h}, nil
}

// recordClaimedBins writes the order's carts: one order_bins row per lift, from
// the plan walk over the carts this allocation claimed (domain.Lifts), in one
// statement (ReplaceOrderBins). Every
// order that claims a cart writes its rows here: one cart or several, a root or
// a compound's leg. The complex hand (handFromComplexPlan) writes it before the
// hand confirms: it is the plan, not a hold.
// An error stops the caller: ErrOwnerEnded when the order ended after its
// claims, anything else because an allocation whose carts are not on record
// must not reach the fleet.
func (a *Allocator) recordClaimedBins(order *orders.Order, steps []resolvedStep, claimed []claimedBin) error {
	claimedAt := make(map[int]int64, len(claimed))
	for _, cb := range claimed {
		claimedAt[cb.stepIndex] = cb.binID
	}
	planned := *order
	if j, err := json.Marshal(steps); err == nil {
		planned.StepsJSON = string(j)
	}
	rows := orders.CartRows(&planned, claimedAt)
	if err := a.db.ReplaceOrderBins(order.ID, rows); err != nil {
		return fmt.Errorf("record the carts of order %d: %w", order.ID, err)
	}
	order.Carts = cartsOf(rows)
	if len(rows) < len(claimed) {
		log.Printf("dispatch: order %d claimed %d carts and its plan sets down %d lifts of them — a claim its plan never sets down has no row",
			order.ID, len(claimed), len(rows))
	}
	return nil
}

// partialToFinishAt is the oldest-held unfinished carrier of payloadCode among
// a node's bins, available to claim, when the part has a partial home — the
// Empty pickup's first choice. nil when the part has no home (a blank claim
// fetches no partial), or none stands here.
func (a *Allocator) partialToFinishAt(atNode []*binsstore.Bin, payloadCode string) (*binsstore.Bin, error) {
	if payloadCode == "" || len(atNode) == 0 {
		return nil, nil
	}
	homes, err := a.db.PartialHomesForPayload(payloadCode)
	if err != nil || len(homes) == 0 {
		return nil, err
	}
	pl, err := a.db.GetPayloadByCode(payloadCode)
	if err != nil || pl == nil {
		return nil, err
	}
	rule, err := a.db.LoadBinTypeRule(payloadCode)
	if err != nil {
		return nil, err
	}
	for _, b := range atNode {
		if !isUnfinished(b.PayloadCode, b.UOPRemaining, pl.UOPCapacity) || b.PayloadCode != payloadCode {
			continue
		}
		if BinUnavailableReason(b, payloadCode, rule) == "" {
			return b, nil
		}
	}
	return nil, nil
}
