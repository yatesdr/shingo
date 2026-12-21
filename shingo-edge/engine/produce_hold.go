package engine

// produce_hold.go: the hold on every produce node. A produce seat's hold
// (pending_uop_delta / pending_uop_payload) is the strokes waiting for the next
// bin of their part, at most one pack (holdCap) in any seat state: the stroke,
// or the flip's carry, that would pass it throws the whole pile away and stops
// the seat (throwAwayPile). Within the pack:
//
//   - an UNBOUND seat holds a tick while a live order is placing a carrier at
//     the node (carrierComing); with none the tick is logged and not held, and
//     a standing pile of any part is dropped with a hold_dropped (no_carrier)
//     row (dropPileAndLogTick). A stroke no cart takes and no hold keeps
//     sends nothing of its own: its draw row (drawRow) is its record;
//   - except BETWEEN BINS: an unbound seat whose last carrier departed
//     through Shingo holds with nothing coming (betweenBins);
//   - the stranded monitor drops such a pile between ticks, every scan and
//     once at boot (sweepProduceHold), except a hold between bins; the boot
//     pass writes off a pile already standing at start;
//   - a bound seat at its pack holds the next bin's strokes without an order
//     (the strict arm of the count rule, protocol.Stroke);
//   - a cutover clears the departing part's hold, in the strand's
//     transaction (cutoverHoldClears);
//   - a sequential flip carries the released position's hold to its
//     partner (carryFlipBucket).
//
// Every drop writes one hold_dropped row in the seat write's own transaction
// (writeSeatsInTx, directly or through writeSeatWithDrops; the cutover's by
// its halves, stampDrops and writeSeatAndDropsIn).
// PIN: TestThrowAway_ACarrierComingNoLongerGrowsThePile, TestStrictPack_PastOnePackThrowsThePileAwayAndStops
// PIN: TestFlipCarry_PastOnePackThePileIsThrownAwayAndThePartnerStops

import (
	"database/sql"
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/uop"
)

// The actors a hold_dropped row names for the drops written here.
const (
	holdDropBySweep   = "edge:sweep"
	holdDropByCutover = "edge:cutover"
	holdDropByFlip    = "edge:flip"
)

// The once-per-episode notes of carrierComing's answers (carrierNoteLogged).
const (
	holdNoteNoCarrier  = "no_carrier"
	holdNoteUnreadable = "unreadable"
	// holdNoteStopped: the seat is stopped (hold_stopped), noted once
	// until the stop is lifted.
	holdNoteStopped = "stopped"
)

// carrierComing asks whether a live order is placing a carrier at the node,
// for an unbound produce seat about to hold (store.DB.LiveOrderPlacing: one
// statement, only on that path; a bound tick never asks). It fails closed: a
// read that errors, or a live leg whose release facts cannot be read, answers
// yes, so nothing is dropped on a guess, and says so. Caller holds countMu.
func (e *Engine) carrierComing(node *processes.Node) bool {
	placing, err := orders.PlacingAt(e.countDB(), node.CoreNodeName)
	p := placing[node.CoreNodeName]
	switch {
	case err != nil:
		log.Printf("produce hold: node %s: %v -- read as a carrier coming: the hold is kept and nothing is dropped",
			node.CoreNodeName, err)
		return true
	case p == orders.PlacingUnreadable:
		e.noteCarrier(node, holdNoteUnreadable, "a live order's release facts cannot be read, so one may be placing a "+
			"carrier here -- the hold is kept and nothing is dropped")
		return true
	case p == orders.PlacingCarrier:
		e.endCarrierNote(node.ID)
		return true
	}
	return false
}

// holdCap is the most a produce seat may set aside: one pack, the claim's
// UOPCapacity, in every seat state (bound or not, strict or not; 0 when the
// claim names no pack), or a strict claim's HoldLimit when it is below the
// pack (NodeClaim.HoldCap, the rule's protocol.CountSettings.HoldCap). Pure.
// The stroke reads the rule's own copy (protocol.Stroke); the hold between bins
// as the sweep asks it (betweenBins), the flip carry (splitFlipCarry) and the
// lift read this one, so every "past one pack" stops at one number. How much
// the bin may take is a different question, the strict arm's
// (NodeClaim.CappedPack).
// PIN: TestHoldCap_EverySiteStopsAtTheSameNumber, TestHoldLimit_PastItThePileIsThrownAwayAndTheNextCartStartsClean
func holdCap(claim *processes.NodeClaim) int {
	return claim.HoldCap()
}

// betweenBins is the rule's protocol.BetweenCarts at the seat as rt read it
// (seatInput): for an unbound produce seat with no carrier coming, whether
// input strokes of part are held between bins: the seat's last carrier
// departed through Shingo (carrierGone, the mark carrierLeft writes on the row
// the tick already read), the seat holds nothing of another part, and the pile
// with them stays within capN (holdCap). pastPack: everything but the size
// says hold, and they would take the pile past it. The stroke asks the rule
// itself (protocol.Stroke); the sweep asks this with input 0
// (sweepProduceHold). Pure.
func betweenBins(rt *processes.RuntimeState, part string, capN, input int) (hold, pastPack bool) {
	in := seatInput(rt)
	return protocol.BetweenCarts(capN, in.Departed, in.Held, in.HeldPart, part, input)
}

// throwAwayPile is the one answer to a stroke or a flip's carry that would take
// a produce seat's pile past one pack (holdCap): the exit conveyor holds no
// bin's worth, so the parts past it went into some other container. In one
// transaction (writeSeatsInTx) it runs write (the caller's guarded statements,
// leaving the hold at 0), sets the stop flag (processes.StopSeatHold, lifted
// by another cart's bind or a person's count) and writes one hold_dropped
// (hold_cap) row of pile (none for 0), naming by, beside the rows
// in also; stroke, the strokes past the pack, is named in its log line and set
// aside nowhere. written false: the seat refused write; committed false: the
// transaction failed (logged). Caller holds countMu.
func (e *Engine) throwAwayPile(node *processes.Node, pile int, pilePart string, stroke int, also []protocol.HoldDropped,
	by string, write func(processes.DBTX) (bool, error)) (committed, written bool) {
	drops := also
	if pile != 0 {
		drops = append(drops, protocol.HoldDropped{PayloadCode: pilePart, Qty: int64(pile), Reason: protocol.HoldDropHoldCap,
			CalledBy: by})
	}
	ok, err := e.writeSeatsInTx(node, drops, func(ex processes.DBTX) (bool, error) {
		if ok, err := write(ex); err != nil || !ok {
			return ok, err
		}
		return true, processes.StopSeatHold(ex, node.ID, by)
	})
	if err != nil {
		log.Printf("produce hold: node %s: throw away %d of part %q past one pack: %v", node.CoreNodeName, pile, pilePart, err)
		e.countFailed(err)
		return false, true
	}
	if !ok {
		return false, false
	}
	e.endUnheldEpisode(node.ID)
	more := ""
	if stroke > 0 {
		more = fmt.Sprintf(", with %d more,", stroke)
	}
	log.Printf("produce hold: node %s: %d of part %s set aside%s would pass one pack -- the pile is thrown "+
		"away (hold_cap) and the seat sets nothing aside until another cart binds here or a person counts", node.CoreNodeName, pile, pilePart, more)
	return true, true
}

// dropPileAndLogTick writes the rule's answer for an unbound produce seat with
// no carrier coming that does not hold between carts
// (protocol.StrokeNotHeld): the stroke is not held, since nothing will take
// it, and is logged once per episode (noteCarrier); a standing pile the rule
// drops goes with its hold_dropped (no_carrier) row in the drop's transaction.
// A refused drop (the seat changed since it was read) returns written false,
// and applyHoldAndReplay re-reads once. Caller holds countMu.
func (e *Engine) dropPileAndLogTick(node *processes.Node, seat processes.SeatAsRead, in protocol.StrokeInput, out protocol.StrokeOutcome) (bound bool, binAttributed int, written bool) {
	if len(out.Drops) > 0 {
		ok, err := e.writeSeatWithDrops(node, out.Drops, func(ex processes.DBTX) (bool, error) {
			return processes.SetSeatHoldBesideDrops(ex, out.Hold, out.HoldPart, seat, true)
		})
		if err != nil {
			log.Printf("produce hold: node %s: drop %d of part %q with no carrier coming: %v", node.CoreNodeName, in.Held, in.HeldPart, err)
			e.countFailed(err)
			return false, 0, true
		}
		if !ok {
			return false, 0, false
		}
		e.endUnheldEpisode(node.ID)
	}
	e.noteCarrier(node, holdNoteNoCarrier, fmt.Sprintf("%d of part %s not held -- no bin is bound and no live order is "+
		"placing a carrier here, so nothing would take it", out.Stretch, in.Part))
	return false, 0, true
}

// throwAway writes the rule's drop past the cap and stop
// (protocol.StrokeThrownAway) through throwAwayPile. A bound strict cart takes
// the rule's charge in the same statement (strictWrite, its hold to 0); an
// unbound seat's pile goes with SetSeatHold on the seat as read and, between
// carts (ForgetDeparture), its departure mark too (CarrierNotSeen), so a cart
// that binds later starts the seat afresh. A cart rename names is recorded as
// that part with its charge (chargeNaming). Caller holds countMu.
func (e *Engine) throwAway(node *processes.Node, seat processes.SeatAsRead, in protocol.StrokeInput, out protocol.StrokeOutcome,
	rename string) (bound bool, binAttributed int, written bool) {
	write := strictWrite(seat, in, out)
	if rename != "" {
		write = e.chargeNaming(node.ID, rename, write)
	}
	if !out.OnCount {
		// throwAwayPile writes the rule's drops and the thrown pile's beside it.
		dropped := len(out.Drops) > 0 || out.ThrownAway != 0
		write = func(ex processes.DBTX) (bool, error) {
			if ok, err := processes.SetSeatHoldBesideDrops(ex, out.Hold, out.HoldPart, seat, dropped); err != nil || !ok || !out.ForgetDeparture {
				return ok, err
			}
			return true, e.recordLinesideCarrierIn(ex, node.ID, domain.UnknownCarrier(), domain.CarrierNotSeen)
		}
	}
	committed, written := e.throwAwayPile(node, out.ThrownAway, out.ThrownAwayPart, out.Stretch, out.Drops, holdDropByTick, write)
	switch {
	case !written:
		return false, 0, false
	case !out.OnCount:
		return false, 0, true
	case !committed:
		return true, 0, true // the count did not move: nothing is emitted
	}
	return true, out.Charge, true
}

// noteCarrier logs, once per episode, what carrierComing found at an unbound
// produce seat; the episode ends when a carrier is coming or a bin binds
// (endCarrierNote). An unreadable order's line also goes to the diagnostics
// page (debugFn): the pile it keeps has no Core record while it stands.
// After the open count commits (afterCount). Caller holds countMu.
func (e *Engine) noteCarrier(node *processes.Node, kind, text string) {
	e.afterCount(func() {
		if e.carrierNoteLogged == nil {
			e.carrierNoteLogged = map[int64]string{}
		}
		if e.carrierNoteLogged[node.ID] == kind {
			return
		}
		e.carrierNoteLogged[node.ID] = kind
		const line = "produce hold: node %s: %s; logged once until a carrier is coming or a bin binds"
		log.Printf(line, node.CoreNodeName, text)
		if kind == holdNoteUnreadable {
			e.debugFn(line, node.CoreNodeName, text)
		}
	})
}

// endCarrierNote ends noteCarrier's episode for a node, after the open count
// commits (afterCount). Caller holds countMu.
func (e *Engine) endCarrierNote(nodeID int64) {
	e.afterCount(func() {
		if e.carrierNoteLogged != nil {
			delete(e.carrierNoteLogged, nodeID)
		}
	})
}

// cutoverClears is the cutover's clear of the departing part's produce holds:
// one guarded drop per seat, written with its hold_dropped row on the strand's
// transaction (writeIn) and logged after its commit (queued).
type cutoverClears struct {
	seats []cutoverClear
}

type cutoverClear struct {
	nodeID int64
	seat   processes.SeatAsRead
	q      queuedDrops
	landed bool
}

// cutoverHoldClears reads what the cutover clears: each produce seat of the
// process holding ticks whose part is not the part of the node's incoming
// produce claim (keepsHoldAcrossCutover), with its hold_dropped (cutover) row
// built. proc is the process before the flip (its active style the departing
// one) and styleID the incoming style. Two statements (the nodes, their
// runtime rows), and the claims of both styles only when a seat holds
// anything. Caller holds countMu, so the seats read here are the seats the
// clear writes; each write still names its seat. nodes and runtimes are the
// process's, read once by the strand for this and the pointer verb.
func (e *Engine) cutoverHoldClears(proc *processes.Process, styleID *int64, nodes []processes.Node,
	runtimes map[int64]*processes.RuntimeState) (*cutoverClears, error) {
	var holding []*processes.Node
	for i := range nodes {
		if rt := runtimes[nodes[i].ID]; rt != nil && rt.PendingUOPDelta > 0 {
			holding = append(holding, &nodes[i])
		}
	}
	c := &cutoverClears{}
	if len(holding) == 0 {
		return c, nil
	}
	incoming := *proc
	incoming.ActiveStyleID = styleID
	claims, err := e.db.NodeClaimsForStyles(store.ClaimStyleIDs(proc, &incoming))
	if err != nil {
		return nil, err
	}
	for _, node := range holding {
		rt := runtimes[node.ID]
		was := claims.Resolve(proc, node, store.ActiveStyleFirst)
		if was == nil || was.Role != protocol.ClaimRoleProduce || was.IsLoaderNode() ||
			keepsHoldAcrossCutover(rt.PendingUOPPayload, claims.Resolve(&incoming, node, store.ActiveStyleFirst)) {
			continue
		}
		drop := protocol.HoldDropped{PayloadCode: rt.PendingUOPPayload, Qty: rt.PendingUOPDelta,
			Reason: protocol.HoldDropCutover, CalledBy: holdDropByCutover}
		c.seats = append(c.seats, cutoverClear{nodeID: node.ID, seat: processes.SeatAsReadOf(rt),
			q: stampDrops(node, []protocol.HoldDropped{drop})})
	}
	return c, nil
}

// keepsHoldAcrossCutover: a hold survives the cutover only when the node's
// incoming claim makes the same part (a same-part changeover). A hold recorded
// with no part replays onto any part, so it never survives one.
func keepsHoldAcrossCutover(heldPart string, incoming *processes.NodeClaim) bool {
	return heldPart != "" && incoming != nil && incoming.Role == protocol.ClaimRoleProduce &&
		incoming.PayloadCode == heldPart
}

// writeIn drops each seat's hold and writes its row on the strand's
// transaction. A seat that changed since it was read is left as it is, with no
// row; under countMu that cannot happen, and the guard costs nothing.
func (c *cutoverClears) writeIn(tx *sql.Tx) error {
	for i := range c.seats {
		s := &c.seats[i]
		ok, err := writeSeatAndDropsIn(tx, func(ex processes.DBTX) (bool, error) {
			return processes.SetSeatHoldBesideDrops(ex, 0, "", s.seat, len(s.q.drops) > 0)
		}, s.q)
		if err != nil {
			return err
		}
		s.landed = ok
	}
	return nil
}

// queued logs each drop that landed, after the strand's commit.
func (c *cutoverClears) queued() {
	for _, s := range c.seats {
		if s.landed {
			dropsQueued(s.q)
		} else {
			log.Printf("produce hold: node %s: the seat changed before the cutover cleared its hold; left as it is", s.q.node)
		}
	}
}

// flipCarry is one sequential flip's division of A's bucket at B: what B's
// bound bin takes (charge), what no bin takes (rest), and B's hold with the
// rest joined (hold of holdPart). foreign: B holds another part's ticks, which
// the rest cannot join, so hold is that hold as it stands. past: the hold with
// the rest would pass one pack.
type flipCarry struct {
	charge, rest, hold int
	holdPart           string
	foreign, past      bool
}

// splitFlipCarry divides a bucket of part carried onto B, from B's seat as
// read: bound, its count, its hold (held of heldPart), pack (B's strict pack,
// strictPackFor; 0 when B's claim is not strict, and then no pack caps the
// bin) and capN (B's holdCap: the most B may set aside). Pure.
//
//   - B's bound bin takes MIN(bucket, room), room = MAX(0, pack - count), or
//     all of it when pack is 0. An unbound B takes nothing into a bin.
//   - When B holds ANOTHER part's ticks, that hold is kept (it is not
//     relabelled) and the rest can join no hold (foreign).
//   - Otherwise the rest joins B's hold of the part, and past reports that
//     the hold would then pass capN (never when capN is 0: no pack).
func splitFlipCarry(bucket int, bound bool, count, held int, heldPart, part string, pack, capN int) flipCarry {
	var c flipCarry
	if bound {
		room := bucket
		if pack > 0 {
			room = max(0, pack-count)
		}
		c.charge = min(bucket, room)
	}
	c.rest = bucket - c.charge
	if held != 0 && !holdIsOf(heldPart, part) {
		c.hold, c.holdPart, c.foreign = held, heldPart, true
		return c
	}
	c.hold, c.holdPart = held+c.rest, heldPart
	if c.rest > 0 {
		c.holdPart = part
	}
	c.past = capN > 0 && c.hold > capN
	return c
}

// carryFlipBucket moves A's bucket of B's part (holdIsOf; another part's stays
// on A) to B at a sequential flip (commitFlip) of two produce claims: the parts
// went into B between A's bin reaching its pack and the RELEASE. B's bound bin
// takes what fits (splitFlipCarry, one produce_tick); the rest takes the arms
// of a strict stroke (chargeStrict), B bound or not, with a flip's outcomes:
//
//   - B stopped: B sets nothing more aside; the rest is set aside nowhere.
//   - B holding another part: that hold stays; the rest is dropped
//     (flip_carry_overflow; the stroke's reason is foreign_hold).
//   - past one pack (holdCap): B's pile and the rest go as one hold_cap row
//     and B stops (throwAwayPile); an unbound B between bins also loses its
//     departure mark, as at a stroke's throwAway (one more read: carrierComing).
//   - otherwise the rest joins B's hold.
//
// A's bucket goes to 0 in the same transaction (writeSeatsInTx), guarded on
// both seats as read; each row it writes names the flip. Caller
// holds countMu. Reads both seats and, with ticks on A, the claims (flipClaims).
func (e *Engine) carryFlipBucket(node, partner *processes.Node) {
	rts, err := e.db.ProcessNodeRuntimes([]int64{node.ID, partner.ID})
	if err != nil {
		log.Printf("release flip: node %s: read the seats to carry the hold: %v", node.CoreNodeName, err)
		return
	}
	a, b := rts[node.ID], rts[partner.ID]
	if a == nil || b == nil || a.PendingUOPDelta <= 0 {
		return
	}
	aClaim, bClaim := e.flipClaims(node, partner)
	if aClaim == nil || aClaim.Role != protocol.ClaimRoleProduce || bClaim == nil || bClaim.Role != protocol.ClaimRoleProduce {
		return
	}
	part := producedPayload(bClaim)
	if !holdIsOf(a.PendingUOPPayload, part) {
		log.Printf("release flip: node %s: its hold of %d of part %q is not carried to %s, which makes %s; it stays for %s's next bin of its part",
			node.CoreNodeName, a.PendingUOPDelta, a.PendingUOPPayload, partner.CoreNodeName, part, node.CoreNodeName)
		return
	}
	c := splitFlipCarry(int(a.PendingUOPDelta), b.ActiveBinID != nil, b.RemainingUOPCached,
		int(b.PendingUOPDelta), b.PendingUOPPayload, part, strictPackFor(bClaim), holdCap(bClaim))
	seatA, seatB := processes.SeatAsReadOf(a), processes.SeatAsReadOf(b)
	// An empty of another part on B that takes parts is recorded as B's part
	// with them, as a stroke's is (chargeNaming).
	named := c.charge > 0 && b.EmptyOfAnotherPart(bClaim)
	carry := func(hold int, holdPart string) func(processes.DBTX) (bool, error) {
		return func(ex processes.DBTX) (bool, error) {
			if ok, err := processes.SetSeatHold(ex, 0, "", seatA); err != nil || !ok {
				return ok, err
			}
			// The charge is decided above on B's count as read, which the statement
			// pins; a cap of count + charge makes it charge exactly that.
			charge := func(ex processes.DBTX) (bool, error) {
				return processes.ChargeSeatUOPStrict(ex, c.charge, b.RemainingUOPCached+c.charge, hold, holdPart, seatB)
			}
			if named {
				charge = e.chargeNaming(partner.ID, part, charge)
			}
			if ok, err := charge(ex); err != nil || !ok {
				return ok, err
			}
			charged := c.charge
			_, err := stationlog.AppendSeat(ex, stationlog.KindHoldCarried, partner.ID, stationlog.Change{Seat: partner.ID,
				Node: partner.CoreNodeName, Part: holdPart, Parts: int64(hold), Count: &charged, Reason: "flip from " + node.CoreNodeName})
			return err == nil, err
		}
	}
	var ok bool
	fate := fmt.Sprintf("held %d", c.hold)
	switch {
	case b.HoldStopped:
		fate = fmt.Sprintf("%d not set aside: it is stopped", c.rest)
		ok, err = e.writeSeatsInTx(partner, nil, carry(int(b.PendingUOPDelta), b.PendingUOPPayload))
	case c.foreign:
		var drops []protocol.HoldDropped
		if c.rest > 0 {
			drops = []protocol.HoldDropped{{PayloadCode: part, Qty: int64(c.rest), Reason: protocol.HoldDropFlipCarryOverflow,
				CalledBy: holdDropByFlip}}
		}
		fate = fmt.Sprintf("%d dropped: it holds %d of part %s", c.rest, c.hold, c.holdPart)
		ok, err = e.writeSeatsInTx(partner, drops, carry(c.hold, c.holdPart))
	case c.past:
		// Between bins (its carrier departed, none coming) B's departure mark
		// goes with the pile, as at a stroke's throwAway.
		forget := carrierGone(b) && !e.carrierComing(partner)
		throw := func(ex processes.DBTX) (bool, error) {
			if ok, err := carry(0, "")(ex); err != nil || !ok || !forget {
				return ok, err
			}
			return true, e.recordLinesideCarrierIn(ex, partner.ID, domain.UnknownCarrier(), domain.CarrierNotSeen)
		}
		fate = fmt.Sprintf("its pile of %d thrown away past one pack: it stops", c.hold)
		var committed bool
		if committed, ok = e.throwAwayPile(partner, c.hold, c.holdPart, 0, nil, holdDropByFlip, throw); ok && !committed {
			return // throwAwayPile logged the failed transaction
		}
	default:
		ok, err = e.writeSeatsInTx(partner, nil, carry(c.hold, c.holdPart))
	}
	switch {
	case err != nil:
		log.Printf("release flip: node %s: carry its hold of %d to %s: %v", node.CoreNodeName, a.PendingUOPDelta, partner.CoreNodeName, err)
		return
	case !ok:
		log.Printf("release flip: node %s: a seat changed under the count lock; its hold of %d is not carried to %s",
			node.CoreNodeName, a.PendingUOPDelta, partner.CoreNodeName)
		return
	}
	e.endUnheldEpisode(node.ID)
	log.Printf("release flip: node %s: its hold of %d of part %s carried to %s (bin +%d, %s)",
		node.CoreNodeName, a.PendingUOPDelta, part, partner.CoreNodeName, c.charge, fate)
	if sink := e.deltaSink(); c.charge > 0 && sink != nil {
		_ = sink.Produced(uop.TickEvent{NodeID: partner.ID, BinID: *b.ActiveBinID, PayloadCode: part,
			BinEpoch: b.ActiveBinEpoch, BinRemainder: c.charge})
	}
}

// flipClaims resolves both positions' claims the way the tick does (the
// active style first), in two statements: the process and its claims.
func (e *Engine) flipClaims(node, partner *processes.Node) (*processes.NodeClaim, *processes.NodeClaim) {
	proc, err := e.db.GetProcess(node.ProcessID)
	if err != nil {
		return nil, nil
	}
	claims, err := e.db.NodeClaimsForStyles(store.ClaimStyleIDs(proc))
	if err != nil {
		return nil, nil
	}
	return claims.Resolve(proc, node, store.ActiveStyleFirst), claims.Resolve(proc, partner, store.ActiveStyleFirst)
}

// sweepProduceHold is the stranded monitor's produce arm, run on every scan
// and once at boot: an UNBOUND produce seat with a hold and no carrier coming
// has its hold dropped with one hold_dropped (sweep) row, unless the tick
// would keep it: a hold between bins (betweenBins) is the tick's to drop. rt
// is the seat as the scan read it, before the lock, and the drop names it in
// its WHERE, so a bind, a tick or a landing written in between refuses the
// drop and the next pass looks again. A bound seat's hold is not dropped (a bin
// at its pack keeps its bucket for the next bin, order or not). A bound seat,
// an unbound seat with no hold, or one holding between bins, costs no
// statement.
func (e *Engine) sweepProduceHold(node *processes.Node, claim *processes.NodeClaim, rt *processes.RuntimeState) {
	if claim == nil || claim.Role != protocol.ClaimRoleProduce || claim.IsLoaderNode() || rt == nil {
		return
	}
	if rt.ActiveBinID != nil || rt.PendingUOPDelta <= 0 {
		return
	}
	if hold, _ := betweenBins(rt, producedPayload(claim), holdCap(claim), 0); hold {
		return
	}
	e.countMu.Lock()
	defer e.countMu.Unlock()
	if e.carrierComing(node) {
		return
	}
	drop := protocol.HoldDropped{PayloadCode: rt.PendingUOPPayload, Qty: rt.PendingUOPDelta,
		Reason: protocol.HoldDropSweep, CalledBy: holdDropBySweep}
	ok, err := e.writeSeatWithDrops(node, []protocol.HoldDropped{drop}, func(ex processes.DBTX) (bool, error) {
		return processes.SetSeatHoldBesideDrops(ex, 0, "", processes.SeatAsReadOf(rt), true)
	})
	switch {
	case err != nil:
		log.Printf("produce hold: node %s: sweep of %d of part %q: %v", node.CoreNodeName, drop.Qty, drop.PayloadCode, err)
	case !ok:
		log.Printf("produce hold: node %s: the seat changed since the sweep read it; its hold is left for the next pass",
			node.CoreNodeName)
	default:
		e.endUnheldEpisode(node.ID)
	}
}
