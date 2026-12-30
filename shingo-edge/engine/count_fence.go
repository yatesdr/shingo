package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/release"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// coreCount is a number Core set for a bin on its way to the bin's seat, with what
// goes with it there.
type coreCount struct {
	processes.CoreCount
	node *processes.Node
	ends holdEnd
	// seat stands in for writeEndingHold's read; nil for none.
	seat *processes.RuntimeState
	// load marks a press's answer: behind a later count the seat still takes its
	// claim and the bin's load from it (setLoad).
	load bool
	// sinceAct: At is the row of an act, and nothing has set the seat's count since
	// (askBook.uncorrected), so the seat's own count can say what it drew.
	sinceAct bool
	// writer names the write in the line that says the seat no longer holds the
	// bin; "" where the door says it.
	writer string
}

// countAtRow is the one writer of a number Core set for a bin (Core's announcement,
// or its answer to a press): under countMu, which every draw holds across its row,
// the number and what the seat's own rows after c.At moved the bin by
// (stationlog.SeatPartsAfter); as Core stated it where it names no row. Where one of
// those rows is a later count of the bin (stationlog.countSupersedes: the other word
// of the same act is one) the seat keeps its own number: a bind binds the bin at it,
// a press's answer sets the claim and the load, and anything else writes nothing. With no
// sink it writes nothing and refuses nothing.
// PIN: TestLineCount_TheCountIsRebasedByTheDrawsAfterItsRow, TestPressCount_TheSeatTakesItAtThePressesRow
// PIN: TestHandleUOPAdjustment_ACountAtItsRowIsRebasedByTheRowsAfterIt, TestHandleUOPAdjustment_ACountThatBindsIsAtItsRowToo
// PIN: TestSeatWriters_TakeTheCountLock, TestClearBin_TheZeroLandsOnlyOnTheClearedCarrier
func (e *Engine) countAtRow(c coreCount) (landed bool, remaining int, err error) {
	var say func()
	underCount(e, func() { landed, say, err = landCount(e, &c) })
	say()
	return landed, c.Count, err
}

// landCount is countAtRow on the open word's transaction, or a statement at a time
// with none open; c then has the number the seat reads. say is the line it owes the
// log, for the caller to write once it has let the lock go. Caller holds countMu.
func landCount(e *Engine, c *coreCount) (landed bool, say func(), err error) {
	sink, stated := e.deltaSink(), c.Count
	if sink == nil {
		return true, func() {}, nil
	}
	c.sinceAct = e.asks.uncorrected(c.At)
	later, err := c.asOfItsRow(e.countDB())
	c.Parts = c.Count - stated
	if err == nil && (later == nil || c.load || c.Onto == processes.OntoEmpty) {
		ends := c.ends
		if ends != (holdEnd{}) {
			ends.at = c.At
		}
		landed, err = e.writeEndingHold(c.node, c.seat, c.Bin, ends, func(ex processes.DBTX) (bool, error) {
			if later != nil && c.load {
				return c.setLoad(ex, later)
			}
			return sink.CountFromCore(ex, c.CoreCount)
		})
	}
	if at := c.At; err == nil && landed && later == nil {
		e.afterCount(func() { e.asks.noteCounted(c.node.ID, at) }) // one rolled back set no count
	}
	said := fmt.Sprintf("seat count: %d for bin %d at node %s, as of row %d/%d", stated, c.Bin, c.node.CoreNodeName, c.At.Era, c.At.ID)
	return landed, func() {
		switch {
		case err != nil:
			log.Printf("%s: %v; keeping the current count", said, err)
		case later != nil:
			log.Printf("%s not applied: the seat set the bin's count after that row (%d now)", said, c.Count)
		case landed:
			log.Printf("%s: %+d since -> %d", said, c.Count-stated, c.Count)
		case c.writer != "":
			e.logRefusedCartWrite(c.writer, c.node.ID, c.node.CoreNodeName, fmt.Sprintf("bin %d", c.Bin), "")
		}
	}, err
}

// asOfItsRow brings c's number up to now: with the seat's rows since c.At, or to the
// seat's own where a later count of the bin stands, and later is then the seat. No
// statement for one that names no row. Of a press Core says the number twice, and
// neither reads a stroke: the first word takes what the seat's count has moved since
// the act (stationlog.SeatPartsSinceAct), the second finds the first
// (stationlog.StatedAt) and reads the seat. Any other reads the rows since, too.
func (c *coreCount) asOfItsRow(ex processes.DBTX) (later *processes.RuntimeState, err error) {
	if c.At == (stationlog.Ref{}) {
		return nil, nil
	}
	if c.sinceAct {
		if parts, ok, err := stationlog.SeatPartsSinceAct(ex, c.node.ID, c.Bin, c.At); err != nil || ok {
			c.Count += parts
			return nil, err
		}
	}
	said, behind, err := stationlog.StatedAt(ex, c.node.ID, c.Bin, c.At)
	if behind = behind && said == c.Count; err == nil && !behind {
		var parts int
		parts, behind, err = stationlog.SeatPartsAfter(ex, c.node.ID, c.Bin, c.At, &c.Count)
		c.Count += parts
	}
	if err != nil {
		return nil, err
	}
	if behind {
		if later, err = processes.GetRuntime(ex, c.node.ID); err == nil {
			c.Count, c.seat = later.RemainingUOPCached, later
		}
	}
	return later, err
}

// setLoad gives the seat c's claim and the load Core left the bin at, forward only,
// while it holds the bin: a count correction as of a later row set the count alone.
func (c coreCount) setLoad(ex processes.DBTX, seat *processes.RuntimeState) (holds bool, err error) {
	if seat.ActiveBinID == nil || *seat.ActiveBinID != c.Bin {
		return false, nil
	}
	if err := processes.SetRuntimeClaim(ex, c.node.ID, c.Claim); err != nil {
		return false, err
	}
	_, err = processes.RefreshEpoch(ex, c.node.ID, c.Bin, c.Epoch)
	return err == nil, err
}

// answerSeat sets the seat p was pressed at to what Core's answer says of its bin,
// as of the row p was made at (seatPressed), while it may take it (takesAnswer). An
// act's goes with the row of its answer (actAnswer).
func (e *Engine) answerSeat(at pressedAt, p *press, c coreCount, part string) {
	c.node, c.Seat, c.Claim, c.At = at.node, processes.CarrierOf(at.seat), persistedClaimID(at.claim), p.row
	switch {
	case p.answer != nil:
		if p.answer.takes(e, at, c) {
			p.answer.part = &part
		}
	case takesAnswer(e, at, c.Bin, c.Epoch):
		e.seatPressed(c, part)
	default:
		e.logRefusedCartWrite(c.writer, at.node.ID, at.node.CoreNodeName, fmt.Sprintf("bin %d", c.Bin), "")
	}
}

// seatPressed sets a seat to what a person's press leaves in its bin: the number
// (countAtRow), then the carrier's part, "" for a known empty, said by the operator,
// or binAtNode's claim fallback puts the claim's part back on it. A seat that has
// let the bin go since takes neither.
func (e *Engine) seatPressed(c coreCount, part string) {
	if landed, _, err := e.countAtRow(c); landed || err != nil {
		e.recordLinesideCarrier(c.node.ID, c.node.CoreNodeName, domain.KnownCarrier(domain.LinesidePayloadCode(part)), domain.CarrierFromOperator)
	}
}

// loadCount is the number a LOAD leaves in bin at epoch. A hand load is no cart this
// Edge's order delivered: it drops the seat's hold and lifts its stop.
func loadCount(bin, epoch int64, n int) coreCount {
	return coreCount{load: true, writer: "LOAD's count", ends: holdEnd{by: holdDropByManualLoad, lift: true},
		CoreCount: processes.CoreCount{Bin: bin, Epoch: epoch, Count: n, By: holdDropByManualLoad, Onto: processes.OntoAny}}
}

// zeroCount is the zero a clear by door by leaves in bin, which stays at the seat, at
// Core's new epoch: an old one has Core discard every count after.
func zeroCount(bin, epoch int64, by, writer string) coreCount {
	return coreCount{load: true, writer: writer,
		CoreCount: processes.CoreCount{Bin: bin, Epoch: epoch, By: by, Onto: processes.OntoRead}}
}

// holdEnd is what a write of a seat's cart or its number ends there; the zero one
// ends nothing.
type holdEnd struct {
	by     string // the actor its rows name
	person bool   // a person's count: whichever cart the seat holds, not another's bind alone
	lift   bool   // a stopped seat's stop too
	// at is the row the write is as of: what the seat set aside after it stays. The
	// zero one ends all of the hold.
	at stationlog.Ref
}

// holdDropByRecount is the actor of the hold drop a person's count writes.
const holdDropByRecount = "edge:recount"

// byRecount is what a person's count ends: the person at the cart has just said what
// is in it, and a hold left standing would replay into the room a low count reopens.
// A lifecycle count ends nothing: the clear follows the actor on the count, fenced or
// not (Core sends a person's count as lifecycle at a seat several stations claim).
// PIN: TestRecount_APersonsCountClearsTheHold, TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames
var byRecount = holdEnd{by: holdDropByRecount, person: true, lift: true}

// writeEndingHold runs write, a write of bin at the seat, with what it ends there, in
// its own transaction (writeSeatWithDrops; none when it ends nothing). One that does
// not land writes nothing. The seat's standing hold goes with one hold_dropped
// (no_carrier) row naming end.by: at a person's count, or at a bind of another bin
// than the one bound, by a stranger (a re-landing of the bin bound ends nothing).
// Of one as of a row, the parts set aside after that row stay: they are the next
// strokes' (stationlog.HeldSince, one statement where a hold stands).
// With end.lift a stopped seat's stop goes too (processes.LiftSeatStop). seat is the
// caller's read under the lock, or one just before it that shows no pile and no stop;
// nil reads it here, and one that cannot be read writes nothing. Caller holds countMu.
// PIN: TestRecount_ASeatThatCannotBeReadWritesNothing
// PIN: TestLanding_TheHoldLandsOnlyOnACartAnOrderOfOursDelivered, TestRecount_APersonsCountClearsTheHold
// PIN: TestActs_ThePileKeepsWhatWasMadeSinceThePress
func (e *Engine) writeEndingHold(node *processes.Node, seat *processes.RuntimeState, bin int64, end holdEnd,
	write func(processes.DBTX) (bool, error)) (bool, error) {
	if end == (holdEnd{}) {
		return write(e.countDB())
	}
	if seat == nil {
		var err error
		if seat, err = processes.GetRuntime(e.countDB(), node.ID); errors.Is(err, sql.ErrNoRows) {
			return write(e.countDB())
		} else if err != nil {
			return false, fmt.Errorf("read what the seat has set aside: %w", err)
		}
	}
	var pile, kept int64
	var rows []protocol.HoldDropped
	if seat.PendingUOPDelta != 0 && (end.person || seat.ActiveBinID == nil || *seat.ActiveBinID != bin) {
		pile = seat.PendingUOPDelta
		if end.at != (stationlog.Ref{}) {
			since, err := stationlog.HeldSince(e.countDB(), node.ID, end.at)
			if err != nil {
				return false, err
			}
			kept = min(since, pile)
			pile -= kept
		}
	}
	if pile != 0 {
		rows = append(rows, protocol.HoldDropped{PayloadCode: seat.PendingUOPPayload, Qty: pile,
			Reason: protocol.HoldDropNoCarrier, CalledBy: end.by})
	}
	kind := stationlog.KindHoldDropped
	if end.person {
		kind = stationlog.KindHoldCleared
	}
	run, lift := e.writeSeatWithDrops, end.lift && seat.HoldStopped
	if lift {
		run = e.writeSeatsInTx
	}
	ok, err := run(node, rows, func(ex processes.DBTX) (bool, error) {
		ok, err := write(ex)
		if err == nil && ok && pile != 0 {
			ok, err = processes.DropSeatHold(ex, node.ID, pile, kept, kind, end.by)
		}
		if err == nil && ok && lift {
			err = processes.LiftSeatStop(ex, node.ID, end.by)
		}
		return ok, err
	})
	if err == nil && ok && pile != 0 {
		e.endUnheldEpisode(node.ID)
	}
	return ok, err
}

// writeReleaseCount writes a release's count onto the cart the press read at
// the seat (rt, including none), only while the seat still holds it as read:
// one statement and its RELEASE row (store.DB.ReleaseCount, recording full and
// the settings of the claim a tick reads) under countMu. When the read named
// the released cart (or none was named), a count from the seat (fromSeat) is
// the seat's own as the statement reads it, so a stroke during the act's round
// trip is in it, and where a person's act waits there it is what the act left in the
// bin (pressedCount); otherwise the count the leg read. A seat changed since the
// read writes nothing (logRefusedCartWrite). The release sends no stream fence:
// Core declares the count at the RELEASE row the returned ref names.
// PIN: TestReleaseCount_GoesOnlyToTheCartThePressRead, TestRelease_ACartLandedDuringTheActKeepsItsCount, TestRelease_AStrokeDuringTheActIsInTheDeclaredCount, TestSeatWriters_TakeTheCountLock
// PIN: TestSeatLog_TheReleaseRowRecordsReleaseFullAndTheSettingsItsRuleRead
func (e *Engine) writeReleaseCount(orderID int64, node *processes.Node, rt *processes.RuntimeState, binID int64, count int, fromSeat, full bool) (int, stationlog.Ref) {
	source, declared := "typed", &count
	read := processes.CarrierOf(rt)
	bin, carried := read.BinID()
	if fromSeat && carried && (binID == 0 || bin == binID) {
		source, declared = "seat", nil
	}
	row := stationlog.Release{Node: node.CoreNodeName, Rule: protocol.CountRuleVersion, ReleaseFull: full}
	if claim := requestedClaimAtNode(e.db, node); claim != nil {
		row.Settings = claim.CountSettings()
	}
	var written int
	var ref stationlog.Ref
	var landed bool
	var err error
	underCount(e, func() {
		var own *int
		if own, err = pressedCount(e, e.db.DB, node, rt); err == nil {
			written, ref, landed, err = e.db.ReleaseCount(orderID, read, declared, own, row)
		}
		if err == nil && landed {
			e.asks.noteCounted(node.ID, ref)
		}
	})
	switch {
	case err != nil:
		// Not retried by place: a write keyed by the node alone is the one
		// that put a released cart's count on the next cart.
		log.Printf("release: node %s declared %d (%s, as the leg read it): the statement failed, nothing written: %v",
			node.CoreNodeName, count, source, err)
		return count, stationlog.Ref{}
	case !landed:
		e.logRefusedCartWrite("release count", node.ID, node.CoreNodeName, read.String(), "")
		log.Printf("release: node %s declared %d (%s, as the leg read it): the seat no longer holds the cart the press read",
			node.CoreNodeName, count, source)
		return count, stationlog.Ref{}
	}
	log.Printf("release: %s at node %s declared %d (%s) at row %d of its log era %d",
		read, node.CoreNodeName, written, source, ref.ID, ref.Era)
	return written, ref
}

// releaseRefused puts back the count a release Core did not take wrote over
// (orders.Manager.OnReleaseRefused): the bin has not left, and Core counts it as
// before. It is Core's word of the count as of the RELEASE's row, so the seat
// adds what it drew since, and a later count of the bin stands.
// PIN: TestReleaseRefused_PutsTheSeatsCountBack
func releaseRefused(e *Engine, took release.Took) {
	e.HandleUOPAdjustment(protocol.UOPAdjustment{CoreNodeName: took.Node, BinID: took.Bin, Epoch: took.Gen,
		NewRemaining: took.Count, Actor: protocol.ActorCoreLifecycle, LogEra: took.LogEra, LogID: took.LogID})
}

// logRefusedCartWrite says, in one line, that a write of a cart's fact found
// the seat no longer holding the cart it was for and wrote nothing: the
// writer, the node, the cart planned and the cart seated. seated "" is read
// here, one read on the refusal path alone. scripts/sim-4x2.sh counts the
// lines by writer in its ledger (refused_cart_writes), so a run that refuses
// says so beside its counts.
// PIN: TestReleaseCount_ARefusedWriteSaysWhichCarts
func (e *Engine) logRefusedCartWrite(writer string, nodeID int64, nodeName, planned, seated string) {
	if seated == "" {
		switch rt, err := e.db.GetProcessNodeRuntime(nodeID); {
		case err != nil:
			seated = fmt.Sprintf("an unread seat (%v)", err)
		default:
			seated = processes.CarrierOf(rt).String()
		}
	}
	log.Printf("cart write refused: %s at node %s was for %s; the seat holds %s", writer, nodeName, planned, seated)
}

// declareReleaseCount writes a release's count on the seat (writeReleaseCount)
// and returns the count written, for the envelope's RemainingUOP, its RELEASE
// row on the wire disposition (LogEra, LogID, Gen). A count from the seat goes on the wire disposition too, as its
// Count, and as its CountSuggested when the screen sent a pre-fill: the
// declaration is Shingo's own number, and a stale pre-fill beside it would
// make Core's AuditReleaseOverride write an override row for every release. A
// typed count keeps the screen's pre-fill, and Core audits the difference. A
// cart drawn below 0 declares what it reads, on the seat, in the log line and
// on the wire: Core writes 0 and records the overpack (released_overpack); an
// older Core refuses the negative with manifest_sync_failed.
// PIN: TestPinNoCart_AStrokePastZeroAndTheReleaseRecordsIt
func (e *Engine) declareReleaseCount(orderID int64, node *processes.Node, rt *processes.RuntimeState, binID int64, count int, disp ReleaseDisposition, wire *protocol.UOPDisposition) *int {
	fromSeat := disp.CountFromSeat()
	written, ref := e.writeReleaseCount(orderID, node, rt, binID, count, fromSeat, disp.DeclareFull)
	if wire != nil && ref.ID != 0 {
		wire.LogEra, wire.LogID, wire.Gen = ref.Era, ref.ID, processes.CarrierOf(rt).Epoch()
	}
	if fromSeat && wire != nil && wire.Kind == protocol.DispositionReleasePartial {
		wire.Count = written
		if wire.CountSuggested != nil {
			suggested := written
			wire.CountSuggested = &suggested
		}
	}
	return &written
}
