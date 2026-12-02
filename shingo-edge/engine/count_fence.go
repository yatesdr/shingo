package engine

import (
	"fmt"
	"log"
	"strconv"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/store/processes"
	"shingoedge/uop"
)

// fencedCount applies a count Core fenced to the carrier bound at node as
// remaining = NewRemaining + (flushed_net - AsOfNet) + unflushed: Core applies
// the windows after AsOfNet on top of its number and this adds them to ours,
// so the two agree. It reports handled=false, and the caller takes the number
// as is, with no AsOfNet/AsOfSeq (an older Core), a fence for another station,
// a slot not holding adj.BinID at adj.Epoch, or no accumulator. An AsOfSeq
// older than the fenced count the slot holds for the same carrier and
// generation is refused (processes.SetCountFenced). A person's count also
// clears the seat's hold (writeCountClearingHold). applied reports whether the
// count landed.
// PIN: TestP0f_EdgeRebasesOnCoresCursor, TestFence_OlderAdjustmentIsIgnored, TestFence_OldCoreKeepsTheAbsoluteWrite, TestFence_AnotherStationsCursorIsNotRebasedOn, TestFence_Statements
func (e *Engine) fencedCount(nodeID int64, rt *processes.RuntimeState, adj protocol.UOPAdjustment) (handled, applied bool, remaining int) {
	sink := e.deltaSink()
	if adj.AsOfNet == nil || adj.AsOfSeq == nil || sink == nil {
		return false, false, 0
	}
	if adj.AsOfStation != e.cfg.StationID() {
		return false, false, 0
	}
	if rt.ActiveBinID == nil || *rt.ActiveBinID != adj.BinID || rt.ActiveBinEpoch != adj.Epoch {
		return false, false, 0
	}

	// One instant (uop.Mutator.WithPending): the flushed net and the unflushed
	// snapshot under the flush lock, and under countMu, which every tick holds
	// across its runtime write and its record, with the write inside both, so
	// no tick lands in the count without also being in the drift. Lock order:
	// countMu, then the flush lock.
	// PIN: TestFence_AdjustmentsRacingTicksAndFlushesKeepTheInvariant
	var (
		drift      int64
		ok         bool
		readFailed bool
	)
	e.countMu.Lock()
	err := sink.WithPending(func(p uop.Pending) error {
		flushed, err := e.db.InventoryDeltaNet(protocol.InvDeltaScopeBin, strconv.FormatInt(adj.BinID, 10), adj.Epoch)
		if err != nil {
			readFailed = true
			return err
		}
		drift = flushed - *adj.AsOfNet + int64(p.Bin(adj.BinID, adj.Epoch))
		remaining = adj.NewRemaining + int(drift)
		seat := &processes.Node{ID: nodeID, CoreNodeName: adj.CoreNodeName}
		ok, err = e.writeCountClearingHold(seat, !protocol.IsLifecycleActor(adj.Actor), func(ex processes.DBTX) (bool, error) {
			return processes.SetCountFenced(ex, nodeID, adj.BinID, adj.Epoch, remaining, *adj.AsOfSeq)
		})
		return err
	})
	e.countMu.Unlock()
	if err != nil {
		// Handled, not applied. Falling back to the absolute write would
		// throw away exactly the windows the fence exists to keep.
		log.Printf("uop_adjustment: fenced count for bin %d at node %s (read failed %t): %v — keeping the current count",
			adj.BinID, adj.CoreNodeName, readFailed, err)
		return true, false, 0
	}
	if !ok {
		log.Printf("uop_adjustment: fenced count %d for bin %d at node %s (as of seq %d) not applied: "+
			"the slot holds a count taken later in the stream, or the carrier moved",
			adj.NewRemaining, adj.BinID, adj.CoreNodeName, *adj.AsOfSeq)
		return true, false, 0
	}
	log.Printf("uop_adjustment: fenced count bin %d at node %s: counted %d, as of net %d seq %d, drift %+d -> %d",
		adj.BinID, adj.CoreNodeName, adj.NewRemaining, *adj.AsOfNet, *adj.AsOfSeq, drift, remaining)
	return true, true, remaining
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
// several stations claim). Caller holds countMu.
// PIN: TestRecount_APersonsCountClearsTheHold
func (e *Engine) writeCountClearingHold(node *processes.Node, person bool, write func(processes.DBTX) (bool, error)) (bool, error) {
	if !person {
		return write(e.db.DB)
	}
	var rows []protocol.HoldDropped
	var pile int64
	var stopped bool
	if rt, err := e.db.GetProcessNodeRuntime(node.ID); err == nil && rt != nil {
		stopped = rt.HoldStopped
		if rt.PendingUOPDelta != 0 {
			pile = rt.PendingUOPDelta
			rows = append(rows, protocol.HoldDropped{PayloadCode: rt.PendingUOPPayload, Qty: pile,
				Reason: protocol.HoldDropNoCarrier, CalledBy: holdDropByRecount})
		}
	}
	ok, err := e.writeEndingHold(node, rows, stopped, func(ex processes.DBTX) (bool, error) {
		if ok, err := write(ex); err != nil || !ok || pile == 0 {
			return ok, err
		}
		return processes.DropSeatHold(ex, node.ID, pile)
	})
	if err == nil && ok && pile != 0 {
		e.endUnheldEpisode(node.ID)
	}
	return ok, err
}

// writeEndingHold runs write with rows, as writeSeatWithDrops does, and when
// lift, also lifts the seat's stop (processes.LiftSeatStop) once write has
// landed, in the same transaction (writeSeatsInTx), so the lift and the rows
// land together. A seat read unstopped costs no statement more. Caller holds
// countMu.
func (e *Engine) writeEndingHold(node *processes.Node, rows []protocol.HoldDropped, lift bool,
	write func(processes.DBTX) (bool, error)) (bool, error) {
	if !lift {
		return e.writeSeatWithDrops(node, rows, write)
	}
	return e.writeSeatsInTx(node, rows, func(ex processes.DBTX) (bool, error) {
		if ok, err := write(ex); err != nil || !ok {
			return ok, err
		}
		return true, processes.LiftSeatStop(ex, node.ID)
	})
}

// writeReleaseCount writes the old carrier's count at a release and returns
// the release's stream fence and the count written: the count is as of the
// last seq allocated and the flushed net plus the unflushed ticks of the
// carrier's (bin, epoch) stream, so Core, which writes it with no generation
// bump and moves its dedup cursor to the fence, skips a delta flushed before
// and delivered after. One instant, as in fencedCount; with no typed count
// (fromSeat) the count is the seat's as the statement finds it, so a stroke
// during the act's round trip is in the count and the net alike. One statement
// (store.ReleaseCountWithCursor). Each unfenced arm logs why and returns a nil
// fence; Core then bumps at the release, as for an Edge that cannot fence.
// PIN: TestRelease_AStrokeDuringTheActIsInTheDeclaredCount, TestPinDropRelease_IsFencedAndChargesTheBinUntilTheLift
func (e *Engine) writeReleaseCount(node *processes.Node, rt *processes.RuntimeState, binID int64, count int, fromSeat bool) (*protocol.ReleaseFence, int) {
	source, declared := "typed", &count
	if fromSeat {
		source, declared = "seat", nil
	}
	unfenced := func(why string, write bool) (*protocol.ReleaseFence, int) {
		if write {
			// Under the count lock, as every seat write. It is never held
			// here: the fenced arm below takes it and drops it before this
			// runs.
			// PIN: TestSeatWriters_TakeTheCountLock
			e.countMu.Lock()
			err := e.db.SetProcessNodeReleaseCount(node.ID, count, clock.Now())
			e.countMu.Unlock()
			if err != nil {
				log.Printf("release: finalize old-bin count for node %s: %v", node.CoreNodeName, err)
			}
		}
		log.Printf("release: node %s declared %d (%s, as the leg read it) — unfenced: %s", node.CoreNodeName, count, source, why)
		return nil, count
	}
	sink := e.deltaSink()
	switch {
	case sink == nil:
		return unfenced("no accumulator", true)
	case rt == nil:
		return unfenced("the leg read no runtime row", true)
	case rt.ActiveBinID == nil:
		return unfenced("no carrier bound at the seat", true)
	case binID != 0 && *rt.ActiveBinID != binID:
		return unfenced(fmt.Sprintf("the bound carrier %d is not the released %d", *rt.ActiveBinID, binID), true)
	}
	bin, epoch := *rt.ActiveBinID, rt.ActiveBinEpoch
	var (
		fence   *protocol.ReleaseFence
		written int
		found   bool
	)
	e.countMu.Lock()
	err := sink.WithPending(func(p uop.Pending) error {
		w, seq, net, ok, err := e.db.ReleaseCountWithCursor(node.ID, declared, protocol.InvDeltaScopeBin, strconv.FormatInt(bin, 10), epoch, clock.Now())
		if err != nil || !ok {
			return err
		}
		written, found = w, true
		fence = &protocol.ReleaseFence{BinID: bin, Epoch: epoch, AsOfSeq: seq, AsOfNet: net + int64(p.Bin(bin, epoch)), AsOfAt: clock.Now().UTC()}
		return nil
	})
	e.countMu.Unlock()
	switch {
	case err != nil && fence == nil:
		return unfenced(fmt.Sprintf("the statement failed: %v", err), true)
	case err != nil:
		log.Printf("release: bin %d epoch %d at node %s declared %d (%s) — unfenced: the accumulator's lock: %v", bin, epoch, node.CoreNodeName, written, source, err)
		return nil, written
	case !found:
		return unfenced("the seat has no runtime row", false)
	}
	log.Printf("release: bin %d epoch %d at node %s declared %d (%s) as of seq %d net %d — fenced",
		bin, epoch, node.CoreNodeName, written, source, fence.AsOfSeq, fence.AsOfNet)
	return fence, written
}

// declareReleaseCount writes a release's count on the seat with its fence
// (writeReleaseCount) and returns the count written, for the envelope's
// RemainingUOP. A count from the seat goes on the wire disposition too, as its
// Count, and as its CountSuggested when the screen sent a pre-fill: the
// declaration is Shingo's own number, and a stale pre-fill beside it would
// make Core's AuditReleaseOverride write an override row for every release. A
// typed count keeps the screen's pre-fill, and Core audits the difference. A
// cart drawn below 0 declares what it reads, on the seat, in the log line and
// on the wire: Core writes 0 and records the overpack (released_overpack); an
// older Core refuses the negative with manifest_sync_failed.
// PIN: TestPinNoCart_AStrokePastZeroAndTheReleaseRecordsIt
func (e *Engine) declareReleaseCount(node *processes.Node, rt *processes.RuntimeState, binID int64, count int, disp ReleaseDisposition, wire *protocol.UOPDisposition) (*int, *protocol.ReleaseFence) {
	fromSeat := disp.CountFromSeat()
	fence, written := e.writeReleaseCount(node, rt, binID, count, fromSeat)
	if fromSeat && wire != nil && wire.Kind == protocol.DispositionReleasePartial {
		wire.Count = written
		if wire.CountSuggested != nil {
			suggested := written
			wire.CountSuggested = &suggested
		}
	}
	return &written, fence
}
