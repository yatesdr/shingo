// seat_repair.go — the seat repair (protocol.AskSeatRepair): a seat holding
// another cart than the bins copy names at its node (seatHolds), or told a
// lower stamp than the copy's there (stampAhead), asks Core with what it held,
// and the answer applies only over that. A snapshot's changed
// nodes record a difference while the copy is actable (recordSeats; every seat
// is on the watch list, PIN: TestBoot_EverySeatIsOnTheWatchList), so not a
// restart's first snapshots, which come before Core's first ack (the boot burst
// ends with the heartbeat); an ack that confirms the copy a restart read back
// records every seat's. The floor pass records and asks
// (strandedMonitor.sweep) once two confirmed copies have stood, one ask
// per seat, seatRepairAskCap a pass; a delivery its landing did not bind asks
// at once (checkDeliveredCarrier), or on Core's first ack (askOwedDeliveries),
// as does a seat just made (askMadeSeats; one a claim write made, behind its
// process's claims report: ClaimsSent), again on Core's next ack when Core
// did not hear its ask in its life (oweExpiredMadeSeatLocked); so do a failed
// or cancelled order (cancelAsksSeatRepair) and Core's seat correction
// (askCorrectedSeat). No door asks again about a difference Core answered
// while it stands (seatAnsweredStandsLocked): a repair that cannot heal says
// so once (sayUnhealed) and stops.

package engine

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"

	"shingo/protocol"
	"shingoedge/corecopy"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// seatRepairAskCap is the most seat repair asks one pass sends (askDue: a
// floor pass, an ack's owed seats, a write's seats just made). The Edge
// outbox drains up to 50 rows a cycle (messaging.DrainBatchSize), every 5 s
// by default, so a pass's asks take under half of one drain and should not
// hold a count's deltas back a cycle; 300 differing seats (an Edge's every
// seat after a Core restore) are asked in 15 passes, and the count-lock holds
// their answers take are spread with them.
const seatRepairAskCap = 20

// seatRepairConfirms is how many heartbeat acks a difference stands through
// before it is asked about (60 s apart), each confirming the bins copy or
// followed by a snapshot that leaves the difference standing: a landing or a
// lift Core is still sending should have reached the Edge by then, so the ask
// is for a difference nothing in flight will close.
const seatRepairConfirms = 2

// seatWatch is a seat that differs from the bins copy (seatDiffers), as last
// compared: what it held (saw), the copy's cart there (core, 0 for none) and
// stamp (stamp, 0 for none), the confirmations since the seat held saw
// (confirms, whatever the copy's cart and stamp on each), whether an ack that
// quoted a bins table other than the copy's has passed since the last
// (acked: ackSeatWatches), and whether Core answered an ask about it at that
// cart and stamp of Core's (answered: not asked again while they stand).
type seatWatch struct {
	saw      protocol.SeatSaw
	core     int64
	stamp    int64
	confirms int
	acked    bool
	answered bool
}

// applySeatRepair is the seat repair's applier: with no cart at the node, the
// cart the held ask saw left (carrierLeftAsSeen); a cart there went to this
// seat as a repair's landing ahead of the answer (landRepair), or the seat
// already held it. Another station's cart, a refusal, or an answer for an ask
// this Edge does not hold (seat nil) leaves every seat as it is. An answer
// marks the difference asked (seatAnswered), but for an expired or failed
// ask, which a later floor pass may ask again where the difference stands; an
// expired one about a seat just made is owed to Core's next ack
// (oweExpiredMadeSeatLocked).
// PIN: TestSeatRepair_ANoneLeavesOnlyWhatTheAskSaw, TestSeatRepair_NotYoursIsNotAskedAgain
// PIN: TestToldStamp_ARepairMovesItByItsStamp, TestSeatRepair_AMadeSeatsExpiredAskIsOwedToTheNextAck
func applySeatRepair(e *Engine, a *protocol.EdgeAnswer, seat *seatAsk, _ *press) {
	if seat != nil && a.Status != protocol.AnswerExpired && a.Status != protocol.AnswerFailed {
		e.seatAnswered(seat)
	}
	if seat != nil && a.Status == protocol.AnswerExpired {
		e.asks.mu.Lock()
		e.asks.oweExpiredMadeSeatLocked(protocol.AskSeatRepair, seat)
		e.asks.mu.Unlock()
	}
	r, err := askInto[protocol.SeatRepairAnswer](a)
	if err != nil {
		log.Printf("seat repair: refused: %v — the seat is left as it is", err)
		return
	}
	if seat == nil {
		return
	}
	switch {
	case r.NotYours:
		log.Printf("seat repair: bin %d at %s is another station's to bind — the seat is left as it is",
			r.BinID, seat.node)
	case r.BinID == 0:
		// The leave and its stamp (0: none), one transaction.
		if err := e.carrierLeftAsSeen(seat.nodeID, seat.node, seat.saw, r.PlacedSeq, stationlog.WordRepair); err != nil {
			log.Printf("seat repair: clear the cart at %s: %v", seat.node, err)
		}
	default:
		e.sayUnhealed(seat, r)
	}
}

// sayUnhealed logs a seat whose repair could not heal it, once per answer:
// Core named its cart at the seat, no landing bound it, the seat still holds
// what the ask saw, and the difference is marked answered, so the seat repair
// is not asked about it again while it stands (seatAnsweredStandsLocked). The
// answer does not say which: the seat refused a landing older than its own
// placement (a restored Core's can be), or Core sent none, judging that the
// seat holds the cart closed (heldClosed, Core's Reseat). It says what a person does:
// Core refuses a count of a bin it has somewhere else. One read.
// PIN: TestSeatRepair_WhatItCannotHealSaysWhatHelps
func (e *Engine) sayUnhealed(seat *seatAsk, r *protocol.SeatRepairAnswer) {
	rt, err := e.db.GetProcessNodeRuntime(seat.nodeID)
	if err != nil || rt == nil {
		return
	}
	saw := seatSawOf(rt)
	if !saw.Same(seat.saw) || seatHolds(saw, r.BinID) {
		return
	}
	e.asks.mu.Lock()
	answered := e.seatAnsweredStandsLocked(seat)
	e.asks.mu.Unlock()
	if !answered {
		return
	}
	log.Printf("seat repair: %[1]s holds %[2]s and Core has bin %[3]d there, placed at stamp %[4]d; no landing bound it at "+
		"the seat, so the repair did not heal it and does not ask again while both stand — on Core's page, move the bin "+
		"that stands at %[1]s there first, and bin %[3]d off it where that is another; then count it",
		seat.node, sawText(saw), r.BinID, r.PlacedSeq)
}

// seatAnswered marks the watched difference an answered ask was about, when the
// seat and the copy's cart still stand as the ask saw them, whatever the copy's
// stamp: the answer is Core's state when it answered.
func (e *Engine) seatAnswered(seat *seatAsk) {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	if w := e.asks.seats[seat.nodeID]; w != nil && w.core == seat.core && w.saw.Same(seat.saw) {
		w.answered = true
	}
}

// seatAnsweredStandsLocked reports whether Core answered the difference seat
// asks about and it stands as answered: the seat's watch is marked
// (seatAnswered) at the same cart of Core's, and the seat holds what it held
// then. compareSeats takes the mark off when the copy's cart or stamp there
// changes. Core's answer would be the same, and a landing the seat refused
// once it refuses again, so the seat repair is not asked again, from any
// door. Caller holds e.asks.mu.
// PIN: TestSeatRepair_ARepairThatCannotHealIsAskedOnce
func (e *Engine) seatAnsweredStandsLocked(seat *seatAsk) bool {
	w := e.asks.seats[seat.nodeID]
	return w != nil && w.answered && w.core == seat.core && w.saw.Same(seat.saw)
}

// cancelAsksSeatRepair reports whether a reconcile after a changeover cancel or
// a failed or cancelled order (reconcileActiveBinAfterCancel) asks the seat
// repair about seat, and puts the copy's word on the seat into it. Where the
// actable copy has a word on the seat's node, the seats at that name are
// compared first (recordSeats): a seat with no difference holds Core's cart,
// and nothing is asked; one whose difference Core answered as it stands is not
// asked again (seatAnsweredStandsLocked). Otherwise it is asked at once, with
// no confirmations: the order's end is the reason. With no such copy it is
// asked unless an answered difference stands. Two reads where the copy has a
// word on the node (recordSeats); none otherwise.
// PIN: TestSeatRepair_ARepairThatCannotHealIsAskedOnce
func (e *Engine) cancelAsksSeatRepair(seat *seatAsk) bool {
	if c, _ := e.actableCopy(); c != nil {
		if _, word := coreCartAt(c, seat.node); word {
			e.recordSeats(func(n *processes.Node) bool { return n.CoreNodeName == seat.node })
			e.asks.mu.Lock()
			defer e.asks.mu.Unlock()
			w := e.asks.seats[seat.nodeID]
			if w == nil {
				return false
			}
			seat.saw, seat.core, seat.stamp = w.saw, w.core, w.stamp
			return !e.seatAnsweredStandsLocked(seat)
		}
	}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	return !e.seatAnsweredStandsLocked(seat)
}

// confirmSeatWatches counts one bins copy confirmation (a heartbeat ack quoting
// the copy's digest, OnCoreAck) on every watched difference.
func (e *Engine) confirmSeatWatches() {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	for _, w := range e.asks.seats {
		w.confirms++
		w.acked = false
	}
}

// ackSeatWatches marks every watched difference with a heartbeat ack that
// quoted a bins table other than the copy's (OnCoreAck): Core's table moved on
// after the push the copy holds, as a busy line's does between pushes (an
// order's inbound row, a generation, a stamp at any watched node), so the ack
// confirms nothing yet. The next snapshot says whether each difference stood
// through it (confirmAckedSeatWatches).
// PIN: TestSeatRepair_OnABusyLineTheSeatsOwnCartConfirms
func (e *Engine) ackSeatWatches() {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	for _, w := range e.asks.seats {
		w.acked = true
	}
}

// confirmAckedSeatWatches counts the confirmation an ack marked
// (ackSeatWatches) on each watched difference still standing once a snapshot
// newer than that ack is applied and compared (ApplyNodeBinsSnapshot, after
// recordSeats): the ask needs the seat's own cart against Core's to have
// stood through the ack, not the whole table to equal the copy. A difference
// that snapshot closed is gone, and one whose seat took another cart is a new
// watch, unmarked. Nothing while the copy is not actable, which is read only
// when a mark is owed: no read and no write in steady state.
// PIN: TestSeatRepair_OnABusyLineTheSeatsOwnCartConfirms, TestSeatRepair_NoAskOnAWordStillInFlight
func (e *Engine) confirmAckedSeatWatches() {
	owed := false
	e.asks.mu.Lock()
	for _, w := range e.asks.seats {
		owed = owed || w.acked
	}
	e.asks.mu.Unlock()
	if !owed {
		return
	}
	if c, _ := e.actableCopy(); c == nil {
		return
	}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	for _, w := range e.asks.seats {
		if w.acked {
			w.confirms++
			w.acked = false
		}
	}
}

// coreCartAt is the cart the bins copy names at node (0 for an empty node) and
// whether the copy has a word on it: none for a name it holds no row for, an
// unknown node, a group, or a node holding more than one bin, whose row names
// only one of them (NodeBinsRow.Bins).
func coreCartAt(c *corecopy.Bins, node string) (cart int64, word bool) {
	r, ok := c.Rows[node]
	if !ok || r.Bins > 1 {
		return 0, false
	}
	switch r.State {
	case protocol.BinsStateEmpty:
		return 0, true
	case protocol.BinsStateOccupied:
		return r.BinID, r.BinID != 0
	}
	return 0, false
}

// stampAhead reports whether the copy's stamp at a seat's node (stamp,
// protocol.NodeBinsRow.PlacedSeq) is above the seat's told stamp: a cart move
// Core made there that the Edge never applied. A seat with no told stamp, or
// a copy with none (an older Core), is no difference by stamp.
func stampAhead(stamp int64, rt *processes.RuntimeState) bool {
	return rt != nil && rt.ToldSeq != nil && stamp > *rt.ToldSeq
}

// epochAdopt is a higher generation of the cart a seat holds that the copy
// names (compareSeats): the seat, as read, and the generation as a refresh.
type epochAdopt struct {
	node    *processes.Node
	rt      *processes.RuntimeState
	refresh protocol.BinEpochRefresh
}

// dueSeat is a seat askDue asks about (a difference compareSeats found, a seat
// owed to an ack, a seat just made), and whether other seats share its node
// name, or may (a seat just made: askMadeSeats, which does not read them);
// askDue then asks only for the seat a landing binds at. owe is a seat owed to
// an ack or just made, which the cap leaves owed to Core's next ack (leaveDue).
type dueSeat struct {
	seat   *seatAsk
	shared bool
	owe    bool
}

// compareSeats is the seat repair's compare over nodes, live seats, as
// runtimes read them, against the actable bins copy: a seat that differs (by
// cart, seatHolds, seats sharing a name as one; or by stamp, stampAhead) is
// watched, its confirmations kept while it holds what it held and an answer
// forgotten when the copy's cart or stamp changes; one that differs in neither,
// or that the copy has no word on (coreCartAt), is forgotten. With all (boot
// and the floor pass), watches of seats not among them go and the due
// differences are asked about (askDue). A higher generation of a held cart is
// adopted (adoptCopyEpochs). Nothing while Core does not answer the seat repair
// or the copy is not actable. It binds nothing and moves no stamp.
// PIN: TestSeatRepair_TwoConfirmsAskOnce, TestSeatRepair_NoWordAsksNothing, TestSeatRepair_TheCapPerPass
// PIN: TestSeatRepair_ACoreCartChangeKeepsTheCount, TestSeatRepair_AStampDiffersOnlyAboveAToldStamp
// PIN: TestSeatRepair_NoAskOnAWordStillInFlight, TestSeatRepair_TheCompareAdoptsAHigherGeneration
func (e *Engine) compareSeats(nodes []processes.Node, runtimes map[int64]*processes.RuntimeState, all bool) {
	if !e.CoreAnswers(protocol.AskSeatRepair) {
		return
	}
	c, _ := e.actableCopy()
	if c == nil {
		return
	}
	byName := map[string][]int{}
	for i := range nodes {
		byName[nodes[i].CoreNodeName] = append(byName[nodes[i].CoreNodeName], i)
	}
	var due []dueSeat
	var adopt []epochAdopt
	e.asks.mu.Lock()
	if e.asks.seats == nil {
		e.asks.seats = map[int64]*seatWatch{}
	}
	if all {
		live := make(map[int64]bool, len(nodes))
		for i := range nodes {
			live[nodes[i].ID] = true
		}
		for id := range e.asks.seats {
			if !live[id] {
				delete(e.asks.seats, id)
			}
		}
	}
	for name, at := range byName {
		core, word := coreCartAt(c, name)
		row := c.Rows[name]
		held := false
		for _, i := range at {
			held = held || seatHolds(seatSawOf(runtimes[nodes[i].ID]), core)
		}
		for _, i := range at {
			id, rt := nodes[i].ID, runtimes[nodes[i].ID]
			saw, ahead := seatSawOf(rt), stampAhead(row.PlacedSeq, rt)
			if word && core != 0 && saw.BinID == core && !ahead && row.Epoch > rt.ActiveBinEpoch {
				adopt = append(adopt, epochAdopt{node: &nodes[i], rt: rt,
					refresh: protocol.BinEpochRefresh{BinID: core, CoreNodeName: name, Epoch: row.Epoch}})
			}
			if !word || (held && !ahead) {
				delete(e.asks.seats, id)
				continue
			}
			w := e.asks.seats[id]
			if w == nil || !w.saw.Same(saw) {
				w = &seatWatch{saw: saw, core: core, stamp: row.PlacedSeq}
				e.asks.seats[id] = w
			} else if w.core != core || w.stamp != row.PlacedSeq {
				w.core, w.stamp, w.answered = core, row.PlacedSeq, false
			}
			if all && w.confirms >= seatRepairConfirms && !w.answered {
				due = append(due, dueSeat{seat: &seatAsk{nodeID: id, node: name, saw: saw, core: core,
					stamp: row.PlacedSeq}, shared: len(at) > 1})
			}
		}
	}
	e.asks.mu.Unlock()
	e.adoptCopyEpochs(adopt)
	e.askDue(due)
}

// adoptCopyEpochs writes each higher generation compareSeats found for the
// cart a seat holds through the epoch refresh's write (adoptEpochRefresh:
// forward only, only while that cart is bound), logged as the bins copy's, not
// as Core's refresh (adoptCopy): a write each, and a read more for one that
// does not land; none in steady state. compareSeats finds none while the
// copy's stamp is ahead: the seat missed a move there, and the repair's
// landing brings the generation, and Core's count where its stamp is above the
// seat's told stamp (processes.LandingBind.Told).
func (e *Engine) adoptCopyEpochs(adopt []epochAdopt) {
	for _, a := range adopt {
		e.adoptEpochRefresh(a.node, a.rt, a.refresh, adoptCopy)
	}
}

// askDue asks about each due seat, by node id, at most seatRepairAskCap of
// them, and leaves the rest as leaveDue says; a seat sharing its node name with
// others asks only when it is the seat a landing with no order binds at
// (landsAt), so one cart is not asked for into two seats.
func (e *Engine) askDue(due []dueSeat) {
	sort.Slice(due, func(i, j int) bool { return due[i].seat.nodeID < due[j].seat.nodeID })
	sent := 0
	for i, d := range due {
		if sent == seatRepairAskCap {
			e.leaveDue(due[i:])
			return
		}
		if d.shared && !e.landsAt(d.seat) {
			continue
		}
		if e.askSeatRepair(d.seat) {
			sent++
		}
	}
}

// leaveDue is what becomes of the due seats a pass's cap left: one owed to an
// ack or just made (dueSeat.owe) is owed to Core's next ack (oweSeatLocked),
// which asks it then, capped again; a difference compareSeats found is asked
// on the floor pass's next pass while it stands. A line says which, how many.
// PIN: TestSeatRepair_SeatsPastTheCapStayOwedToTheNextAck
func (e *Engine) leaveDue(rest []dueSeat) {
	owed := 0
	e.asks.mu.Lock()
	for _, d := range rest {
		if d.owe {
			e.asks.oweSeatLocked(d.seat)
			owed++
		}
	}
	e.asks.mu.Unlock()
	if owed > 0 {
		log.Printf("seat repair: %d more seat(s) past %d asks a pass; owed to Core's next heartbeat ack", owed,
			seatRepairAskCap)
	}
	if n := len(rest) - owed; n > 0 {
		log.Printf("seat repair: %d more seat(s) differ from Core's copy; asked about on the next pass", n)
	}
}

// landsAt reports whether seat is the one a landing with no order binds at
// among the seats sharing its node name (GetProcessNodeByCoreNodeNameForOrder).
// One read.
func (e *Engine) landsAt(seat *seatAsk) bool {
	n, err := e.db.GetProcessNodeByCoreNodeNameForOrder(seat.node, "")
	return err == nil && n != nil && n.ID == seat.nodeID
}

// recordSeats is compareSeats, recording and not asking, for the seats pick
// chooses with every seat sharing a chosen seat's node name: two reads (the
// seats, then their runtime rows) and a write per generation adopted, none
// while Core does not answer the seat repair or the copy is not actable.
func (e *Engine) recordSeats(pick func(*processes.Node) bool) {
	if !e.CoreAnswers(protocol.AskSeatRepair) {
		return
	}
	if c, _ := e.actableCopy(); c == nil {
		return
	}
	nodes, err := e.db.ListProcessNodes()
	if err != nil {
		log.Printf("seat repair: read the seats: %v", err)
		return
	}
	names := map[string]bool{}
	for i := range nodes {
		if pick(&nodes[i]) {
			names[nodes[i].CoreNodeName] = true
		}
	}
	var seats []processes.Node
	for _, n := range nodes {
		if names[n.CoreNodeName] {
			seats = append(seats, n)
		}
	}
	if len(seats) == 0 {
		return
	}
	runtimes, err := e.db.ProcessNodeRuntimes(nodeIDsOf(seats))
	if err != nil {
		log.Printf("seat repair: read the seats' carts: %v", err)
		return
	}
	e.compareSeats(seats, runtimes, false)
}

// askSeatRepair sends the seat repair for seat and waits for nothing: the
// answer and the repair's landing apply on arrival (applySeatRepair,
// landRepair). It reports whether an ask went out; one for the seat already
// out sends none, a difference Core answered as it stands sends none
// (seatAnsweredStandsLocked), and a send that failed is logged.
func (e *Engine) askSeatRepair(seat *seatAsk) bool {
	e.asks.mu.Lock()
	answered := e.seatAnsweredStandsLocked(seat)
	e.asks.mu.Unlock()
	if answered {
		return false
	}
	_, err := askCore(e, protocol.AskSeatRepair, protocol.SeatRepairRequest{Node: seat.node, Saw: seat.saw}, 0, nil, seat)
	switch {
	case err == nil, errors.Is(err, ErrAskPending):
		stamp := ""
		if seat.stamp != 0 {
			stamp = fmt.Sprintf(", its latest move stamped %d", seat.stamp)
		}
		why := fmt.Sprintf("Core's copy has %s there%s", cartText(seat.core), stamp)
		if seat.made {
			why = "the seat was just made"
		}
		log.Printf("seat repair: %s holds %s and %s — asking Core", seat.node, sawText(seat.saw), why)
		return true
	case errors.Is(err, errSeatAsked):
		return false
	}
	log.Printf("seat repair: ask about %s: %v", seat.node, err)
	return false
}

// askDeliveredSeat asks the seat repair at once about a seat its delivery's
// landing did not bind (checkDeliveredCarrier): the order says binID came, so
// no compare and no confirmations are waited for. rt is the seat as the check
// read it, and order the UUID of the order that delivered it, which the ask
// carries (seatAsk.order). Before the first ack since this Edge started the
// ask is owed to it (askOwedDeliveries); nothing while Core does not answer the
// seat repair.
// PIN: TestSeatRepair_ADeliveredNotBoundAsksAtOnce, TestSeatRepair_ADeliveredNotBoundBeforeTheFirstAckAsksOnIt
// PIN: TestRepairLanding_TheCartOurOrderDeliveredKeepsThePile
func (e *Engine) askDeliveredSeat(node *processes.Node, rt *processes.RuntimeState, binID int64, order string) {
	if !e.answersSeatRepairOrOwe(node, binID, order) {
		return
	}
	e.askSeatRepair(&seatAsk{nodeID: node.ID, node: node.CoreNodeName, saw: seatSawOf(rt), core: binID, order: order})
}

// owedDelivery is a seat repair owed to an ack: the seat's Core node name, the
// cart its order delivered and that order's UUID, or bin 0 and no order for a
// seat just made (askMadeSeats, oweExpiredMadeSeatLocked).
type owedDelivery struct {
	node  string
	bin   int64
	order string
}

// oweExpiredMadeSeatLocked owes the seat repair about a seat just made whose
// ask Core did not hear in its life (protocol.AskTTL: forgotten unanswered,
// forgetExpiredLocked, or answered expired, applySeatRepair) to Core's next
// ack (asksOnAck), as a seat made before the first ack is owed to that one.
// Any other ask is not owed. Caller holds b.mu.
// PIN: TestSeatRepair_AMadeSeatsExpiredAskIsOwedToTheNextAck
func (b *askBook) oweExpiredMadeSeatLocked(kind string, seat *seatAsk) {
	if kind != protocol.AskSeatRepair || seat == nil || !seat.made {
		return
	}
	b.oweSeatLocked(seat)
}

// oweSeatLocked owes the seat repair about seat to Core's next ack
// (asksOnAck): its node, and the cart and order a delivery not bound names
// (core, order), which a seat just made does not (bin 0: madeSeatAsk asks it).
// Caller holds b.mu.
func (b *askBook) oweSeatLocked(seat *seatAsk) {
	if b.owed == nil {
		b.owed = map[int64]owedDelivery{}
	}
	b.owed[seat.nodeID] = owedDelivery{node: seat.node, bin: seat.core, order: seat.order}
}

// answersSeatRepairOrOwe reports whether this run's last ack named the seat
// repair. Until this run has one (corelink.Link.Heard) it records binID's
// delivery at node by order (bin 0, no order: the seat was just made) as owed to
// it (askBook.owed), in the lock asksOnAck takes it under. That is not whether Core answers the
// kind (corelink.Link.Takes), which the run before's word may say.
func (e *Engine) answersSeatRepairOrOwe(node *processes.Node, binID int64, order string) bool {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	if e.link.Heard() {
		return e.link.Takes(protocol.AskSeatRepair) == nil
	}
	if e.asks.owed == nil {
		e.asks.owed = map[int64]owedDelivery{}
	}
	e.asks.owed[node.ID] = owedDelivery{node: node.CoreNodeName, bin: binID, order: order}
	return false
}

// askOwedDeliveries sends the seat repairs owed to an ack, for each seat
// that still does not hold the cart its order delivered, and each seat just
// made that no cart word has told a stamp since (madeSeatAsk), naming what it
// holds now: one read a seat, and the asks capped (askDue), those past the cap
// owed to the next ack (leaveDue). A seat bound to the cart since, or unread,
// is asked nothing.
// PIN: TestSeatRepair_SeatsPastTheCapStayOwedToTheNextAck
func (e *Engine) askOwedDeliveries(owed map[int64]owedDelivery) {
	var due []dueSeat
	for nodeID, d := range owed {
		if d.bin == 0 {
			if s := e.madeSeatAsk(nodeID, d.node); s != nil {
				due = append(due, dueSeat{seat: s, shared: true, owe: true})
			}
			continue
		}
		rt, err := e.db.GetProcessNodeRuntime(nodeID)
		if err != nil {
			log.Printf("seat repair: read the seat at %s, delivered bin %d before Core's first ack: %v", d.node, d.bin, err)
			continue
		}
		if rt == nil || (rt.ActiveBinID != nil && *rt.ActiveBinID == d.bin) {
			continue
		}
		due = append(due, dueSeat{seat: &seatAsk{nodeID: nodeID, node: d.node, saw: seatSawOf(rt), core: d.bin,
			order: d.order}, owe: true})
	}
	e.askDue(due)
}

// askMadeSeats asks the seat repair at once about each seat just made
// (processes.EnsureRuntimeRow committed) by a write that changes no claim
// (StationService.SetSeatsMade, ChangeoverService.SetSeatsMade,
// resolveToolingNodes), and a claim write's once its claims report is out
// (ClaimsSent; an ack's sweep, asksOnAck). A new seat has no told stamp, so
// Core lets its draws stand charged to nothing (DESIGN M6 row 0); Core's
// answer binds the cart at its node at its placement's stamp (landRepair), or
// tells the stamp of the placement that left it empty (carrierLeftAsSeen). An
// ask before an ack names Core's kinds, one Core did not hear in its life, or
// one past the cap is owed to the next ack (askOwedDeliveries). Two reads.
// PIN: TestSeatRepair_ASeatMadeWhereCoreHoldsACartIsBoundToItAtOnce, TestSeatRepair_EveryDoorThatMakesASeatAsksForIt
// PIN: TestSeatRepair_SeatsPastTheCapStayOwedToTheNextAck
// PIN: TestSeatRepair_ASeatMadeBeforeTheFirstAckAsksOnIt, TestSeatRepair_ADrawAfterAMadeSeatsBindChargesTheCart
// PIN: TestLevelSweep_ASeatMadeAtCoresFullCartMintsNothing, TestSeatRepair_AMadeSeatsExpiredAskIsOwedToTheNextAck
func (e *Engine) askMadeSeats(ids []int64) {
	var due []dueSeat
	for _, id := range ids {
		node, err := e.db.GetProcessNode(id)
		if err != nil {
			log.Printf("seat repair: read seat %d, just made: %v", id, err)
			continue
		}
		if !e.answersSeatRepairOrOwe(node, 0, "") {
			continue
		}
		if s := e.madeSeatAsk(id, node.CoreNodeName); s != nil {
			due = append(due, dueSeat{seat: s, shared: true, owe: true})
		}
	}
	e.askDue(due)
}

// claimsWait is a seat a claim write made, held for its process's claims
// report (askBook.claimsWait): the process, and whether an ack has passed
// since it began to wait.
type claimsWait struct {
	process int64
	acked   bool
}

// awaitClaimsReport holds the seats a claim write made in processID (a claim
// save's derivation, deriveSeats, or a positions write, a position being a
// claim at Core: StationService.SetPositionSeatsMade) for the process's claims
// report, so Core takes the claim before it answers their seat repair: Core
// places a cart standing at a node a station newly claims (shingo-core
// plantclaims placeClaimedCarts), and an answer after that binds the cart at
// the claim's stamp, so the seat's draws count on it. ClaimsSent asks them
// once the report is in the outbox; an ack's sweep asks one whose report never
// came (claimsWaitDueLocked). Memory only: after a restart the floor pass asks
// a seat holding no cart where the bins copy names one.
// PIN: TestSeatRepair_AClaimSavesSeatIsAskedBehindItsClaimsReport, TestSeatRepair_EveryDoorThatMakesASeatAsksForIt
// PIN: TestScenario_MadeSeat_AFlowSaveAtACartsNodeCountsItsDrawsAtCore
// PIN: TestScenario_MadeSeat_AScreenPositionAtACartsNodeCountsItsDrawsAtCore
func (e *Engine) awaitClaimsReport(processID int64, ids []int64) {
	if len(ids) == 0 {
		return
	}
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	if e.asks.claimsWait == nil {
		e.asks.claimsWait = map[int64]claimsWait{}
	}
	for _, id := range ids {
		e.asks.claimsWait[id] = claimsWait{process: processID}
	}
}

// ClaimsSent is the claims publisher's hook once processIDs' claims reports
// are in the outbox (messaging PlantClaimsPublisher.Sent): each seat a claim
// write made in them and held for the report (awaitClaimsReport) is asked
// now, behind it, as askMadeSeats asks. Nothing, and no statement, when none
// waits.
// PIN: TestSeatRepair_AClaimSavesSeatIsAskedBehindItsClaimsReport
func (e *Engine) ClaimsSent(processIDs []int64) {
	e.asks.mu.Lock()
	var ids []int64
	for id, w := range e.asks.claimsWait {
		if slices.Contains(processIDs, w.process) {
			ids = append(ids, id)
			delete(e.asks.claimsWait, id)
		}
	}
	e.asks.mu.Unlock()
	if len(ids) > 0 {
		slices.Sort(ids)
		e.askMadeSeats(ids)
	}
}

// publishAwaited publishes the claims report of each process a held seat waits
// on (awaitClaimsReport, publishPlantClaims), for a write no spec-change
// doorbell follows: the loader take, whose windows are positions. The report
// releases the seats behind it (ClaimsSent). Nothing when none waits.
// PIN: TestLoaderTake_AScreenItMakesAsksBehindItsClaimsReport
func (e *Engine) publishAwaited() {
	e.asks.mu.Lock()
	var procs []int64
	for _, w := range e.asks.claimsWait {
		if !slices.Contains(procs, w.process) {
			procs = append(procs, w.process)
		}
	}
	e.asks.mu.Unlock()
	slices.Sort(procs)
	for _, p := range procs {
		e.publishPlantClaims(p)
	}
}

// claimsWaitDueLocked is an ack's sweep of the held seats: each one an ack
// has passed since it began to wait, whose report never came (its publish
// failed, or no write rang one), is taken to be asked now; the rest are marked
// for the next ack. An ack is a minute apart, and the report waits a fraction
// of a second, so the sweep asks only a seat whose report was lost. Caller
// holds b.mu.
func (b *askBook) claimsWaitDueLocked() []int64 {
	var due []int64
	for id, w := range b.claimsWait {
		if w.acked {
			due = append(due, id)
			delete(b.claimsWait, id)
			continue
		}
		w.acked = true
		b.claimsWait[id] = w
	}
	slices.Sort(due)
	return due
}

// madeSeatAsk is the seat repair ask about the seat just made at node, naming
// what it holds now; nil for a seat a cart word has told a stamp since (its
// carts are judged: nothing to ask), or one unread. One read.
func (e *Engine) madeSeatAsk(nodeID int64, node string) *seatAsk {
	rt, err := e.db.GetProcessNodeRuntime(nodeID)
	if err != nil || rt == nil {
		log.Printf("seat repair: read the seat at %s, just made: %v", node, err)
		return nil
	}
	if rt.ToldSeq != nil {
		return nil
	}
	return &seatAsk{nodeID: nodeID, node: node, saw: seatSawOf(rt), made: true}
}

// PlacedSeqHigh is the highest told stamp of any seat of this Edge (the
// highest placement stamp of a cart word it applied at a seat's node:
// tellSeats), 0 for none, for the heartbeat
// (protocol.EdgeHeartbeat.PlacedSeqHigh): a Core whose placement sequence is
// behind it moves the sequence up to it. Memory.
// PIN: TestPlacedSeqHigh_IsTheHighestStampASeatHasBound, TestPlacedSeqHigh_IsTheHighestToldStamp
func (e *Engine) PlacedSeqHigh() int64 { return e.placedSeqHigh.Load() }

// loadPlacedSeqHigh reads the highest told stamp the seats hold
// (processes.MaxToldSeq), once, at Start: one statement. A failed read leaves
// it at what the cart words raise it to.
func (e *Engine) loadPlacedSeqHigh() {
	high, err := e.db.MaxToldSeq()
	if err != nil {
		log.Printf("seat repair: read the highest told stamp: %v", err)
		return
	}
	e.notePlacedSeq(high)
}

// notePlacedSeq raises PlacedSeqHigh to seq, a stamp a seat has been told.
func (e *Engine) notePlacedSeq(seq int64) {
	for {
		cur := e.placedSeqHigh.Load()
		if seq <= cur || e.placedSeqHigh.CompareAndSwap(cur, seq) {
			return
		}
	}
}

// tellSeats is a cart word's told stamp: seq, the placement stamp of word (a
// stationlog Word*) applied at node, is told to every seat at node, whichever
// cart each holds, as a max (processes.TellSeats), and raises PlacedSeqHigh
// when a seat's stamp rose, after the commit. The stamp and its told row (the
// word and cart, the cart it names, 0 for none) are written in the word's
// transaction (inWord) with the bind or leave it causes, so a kill between
// them loses both and a replay writes each once; a failure fails the word.
// Nothing for a word with no stamp (seq 0: an older Core's, a repair at a
// node with no placement). Caller holds countMu. The bins copy's rows never
// call it.
// PIN: TestToldStamp_APickupAndARetireOfAnotherCartMoveIt, TestToldStamp_OutOfOrderWordsLeaveTheHigher
// PIN: TestToldStamp_TwoSeatsOnOneNodeBothMove, TestToldStamp_NeitherAFeedRowNorAnUnstampedWordMovesIt
// PIN: TestToldStamp_ARepairMovesItByItsStamp, TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing
func (e *Engine) tellSeats(node string, seq int64, word string, cart int64) {
	moved, err := e.db.TellProcessNodeSeats(e.countDB(), node, seq, word, cart)
	if err != nil {
		e.countFailed(fmt.Errorf("%s: tell the seats at %s stamp %d: %w", word, node, seq, err))
		return
	}
	if moved {
		e.afterCount(func() { e.notePlacedSeq(seq) })
	}
}

// cartText names a cart, 0 for none, for a log line.
func cartText(binID int64) string {
	if binID == 0 {
		return "no cart"
	}
	return fmt.Sprintf("bin %d", binID)
}
