package engine

import (
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// countAtRow writes a count Core declared at row at of this station's log (the
// line count's reply; Core's announcement naming the row, UOPAdjustment.LogID)
// to the seat at node: n plus what the seat's own rows after at moved cart's
// count by, signed as Core's fold places them (stationlog.SeatPartsAfter),
// under countMu, which every draw holds across its row, so the seat and Core
// count the same strokes on top of it (D34). A row after at that set the
// cart's count (a count, the other copy of this one's included; a RELEASE; a
// bind by count or load; a count correction as of a later row) supersedes it:
// nothing is written. write is the door's count write, given the sum. A
// person's count clears the seat's hold (writeCountClearingHold).
// PIN: TestLineCount_TheCountIsRebasedByTheDrawsAfterItsRow
// PIN: TestHandleUOPAdjustment_ACountAtItsRowIsRebasedByTheRowsAfterIt
func (e *Engine) countAtRow(node *processes.Node, cart int64, n int, actor string, at stationlog.Ref,
	write func(ex processes.DBTX, remaining int) (bool, error)) (applied bool, remaining int, err error) {
	var parts int
	var superseded bool
	e.countMu.Lock()
	applied, err = e.writeCountClearingHold(node, !protocol.IsLifecycleActor(actor), func(ex processes.DBTX) (bool, error) {
		var err error
		if parts, superseded, err = stationlog.SeatPartsAfter(ex, node.ID, cart, at); err != nil || superseded {
			return false, err
		}
		remaining = n + parts
		return write(ex, remaining)
	})
	e.countMu.Unlock()
	switch {
	case err != nil:
		log.Printf("record count: the count %d of bin %d at node %s as of row %d/%d: %v — keeping the current count",
			n, cart, node.CoreNodeName, at.Era, at.ID, err)
	case superseded:
		log.Printf("record count: the count %d of bin %d at node %s as of row %d/%d not applied: the seat set the "+
			"cart's count after that row", n, cart, node.CoreNodeName, at.Era, at.ID)
	case !applied:
		e.logRefusedCartWrite("Record Count", node.ID, node.CoreNodeName, fmt.Sprintf("bin %d", cart), "")
	default:
		log.Printf("record count: bin %d at node %s: counted %d as of row %d/%d, %+d since -> %d",
			cart, node.CoreNodeName, n, at.Era, at.ID, parts, remaining)
	}
	return applied, remaining, err
}

// holdDropByRecount is the actor of the hold drop a person's count writes.
const holdDropByRecount = "edge:recount"

// writeCountClearingHold runs a count's write and, for a person's count
// (person), in the same transaction drops the seat's standing hold with one
// hold_dropped (no_carrier) row by edge:recount, at any count, and lifts a
// stopped seat's stop: the person at the cart has just said what is in it, and
// a hold left standing would replay into the room a low count reopens. A count
// that does not land writes nothing. A lifecycle count writes alone and
// touches neither: the clear follows the actor on the count, fenced or not,
// not which statement ran (Core sends a person's count as lifecycle at a seat
// several stations claim). Inside a count (the Material page's, countInTx) it
// reads and writes on the count's transaction (countDB). Caller holds countMu.
// PIN: TestRecount_APersonsCountClearsTheHold, TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames
func (e *Engine) writeCountClearingHold(node *processes.Node, person bool, write func(processes.DBTX) (bool, error)) (bool, error) {
	if !person {
		return write(e.countDB())
	}
	var rows []protocol.HoldDropped
	var pile int64
	var stopped bool
	if rt, err := processes.GetRuntime(e.countDB(), node.ID); err == nil && rt != nil {
		stopped = rt.HoldStopped
		if rt.PendingUOPDelta != 0 {
			pile = rt.PendingUOPDelta
			rows = append(rows, protocol.HoldDropped{PayloadCode: rt.PendingUOPPayload, Qty: pile,
				Reason: protocol.HoldDropNoCarrier, CalledBy: holdDropByRecount})
		}
	}
	ok, err := e.writeEndingHold(node, rows, stopped, holdDropByRecount, func(ex processes.DBTX) (bool, error) {
		if ok, err := write(ex); err != nil || !ok || pile == 0 {
			return ok, err
		}
		return processes.DropSeatHold(ex, node.ID, pile, stationlog.KindHoldCleared, holdDropByRecount)
	})
	if err == nil && ok && pile != 0 {
		e.endUnheldEpisode(node.ID)
	}
	return ok, err
}

// writeEndingHold runs write with rows, as writeSeatWithDrops does, and when
// lift, also lifts the seat's stop (processes.LiftSeatStop) once write has
// landed, in the same transaction (writeSeatsInTx), so the lift and the rows
// land together; its row names by. A seat read unstopped costs no statement
// more. Caller holds countMu.
func (e *Engine) writeEndingHold(node *processes.Node, rows []protocol.HoldDropped, lift bool, by string,
	write func(processes.DBTX) (bool, error)) (bool, error) {
	if !lift {
		return e.writeSeatWithDrops(node, rows, write)
	}
	return e.writeSeatsInTx(node, rows, func(ex processes.DBTX) (bool, error) {
		if ok, err := write(ex); err != nil || !ok {
			return ok, err
		}
		return true, processes.LiftSeatStop(ex, node.ID, by)
	})
}

// writeReleaseCount writes a release's count onto the cart the press read at
// the seat (rt, including none), only while the seat still holds it as read:
// one statement and its RELEASE row (store.DB.ReleaseCount, recording full and
// the settings of the claim a tick reads) under countMu. When the read named
// the released cart (or none was named), a count from the seat (fromSeat) is
// the seat's own as the statement reads it, so a stroke during the act's round
// trip is in it; otherwise the count the leg read. A seat changed since the
// read writes nothing (logRefusedCartWrite). The release sends no stream fence:
// Core declares the count at the RELEASE row the returned ref names.
// PIN: TestReleaseCount_GoesOnlyToTheCartThePressRead, TestRelease_ACartLandedDuringTheActKeepsItsCount, TestRelease_AStrokeDuringTheActIsInTheDeclaredCount, TestSeatWriters_TakeTheCountLock
// PIN: TestSeatLog_TheReleaseRowRecordsReleaseFullAndTheSettingsItsRuleRead
func (e *Engine) writeReleaseCount(node *processes.Node, rt *processes.RuntimeState, binID int64, count int, fromSeat, full bool) (int, stationlog.Ref) {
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
	e.countMu.Lock()
	written, ref, landed, err := e.db.ReleaseCount(read, declared, row)
	e.countMu.Unlock()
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
func (e *Engine) declareReleaseCount(node *processes.Node, rt *processes.RuntimeState, binID int64, count int, disp ReleaseDisposition, wire *protocol.UOPDisposition) *int {
	fromSeat := disp.CountFromSeat()
	written, ref := e.writeReleaseCount(node, rt, binID, count, fromSeat, disp.DeclareFull)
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
