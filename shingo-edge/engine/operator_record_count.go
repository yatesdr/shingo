package engine

import (
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// RecordBinCount is the operator at the line correcting the count on the
// carrier in front of them, and telling Core first (declareCount), which
// records it and announces it to every station; a refusal writes nothing and
// goes to the screen. The seat is written from Core's reply while it holds the
// carrier: at the log row the ask named, rebased by the seat's rows after it
// (countAtRow); as stated where the reply is fenced (Core did not count it at
// a row), dropping the seat's hold. Any other as is with Core's stamp
// (catching up a generation), refused when the seat holds another carrier. It
// starts no new generation: a count fixes a number inside the carrier's
// current life.
// PIN: TestRecordBinCount_DeclaresToCoreAndTakesTheAnswerBack, TestRecordBinCount_WritesNothingLocallyWhenCoreRefuses
// PIN: TestLineCount_TheCountIsRebasedByTheDrawsAfterItsRow, TestCount_ACountWithNoRowIsWrittenAsStated
func (e *Engine) RecordBinCount(nodeID int64, actualUOP int, actor string) error {
	if actualUOP < 0 {
		return fmt.Errorf("count must be 0 or more")
	}
	node, rt, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}
	counted, rt, at, err := e.declareCount(nodeID, node.CoreNodeName, rt, actualUOP, actor)
	var out *PressOut
	if errors.As(err, &out) {
		return out
	}
	if err != nil {
		return fmt.Errorf("record count: %w", err)
	}

	remaining := counted.UOPRemaining
	// claim.ID is 0 for a synthesized Core-loader claim — pass nil, not a 0 FK.
	var claimIDPtr *int64
	if claim != nil && claim.ID != 0 {
		claimIDPtr = &claim.ID
	}
	holds := rt != nil && rt.ActiveBinID != nil && *rt.ActiveBinID == counted.BinID
	switch {
	case counted.AsOfNet != nil && e.deltaSink() != nil && holds && rt.ActiveBinEpoch == counted.DeltaEpoch:
		read := processes.CarrierOf(rt)
		e.countMu.Lock()
		ok, err := e.writeCountClearingHold(node, true, func(ex processes.DBTX) (bool, error) {
			return processes.SetRuntimeClaimCountAndEpoch(ex, read, claimIDPtr, counted.UOPRemaining, counted.BinID,
				counted.DeltaEpoch, actor, stationlog.Ref{})
		})
		e.countMu.Unlock()
		if err != nil || !ok {
			log.Printf("record_count: count %d for bin %d at node %s not written (%v): the seat changed under it",
				counted.UOPRemaining, counted.BinID, node.CoreNodeName, err)
			return nil
		}
	case counted.AsOfNet == nil && at != (stationlog.Ref{}) && e.deltaSink() != nil && holds:
		read := processes.CarrierOf(rt)
		ok, n, _ := e.countAtRow(node, counted.BinID, counted.UOPRemaining, actor, at,
			func(ex processes.DBTX, n int) (bool, error) {
				return processes.SetRuntimeClaimCountAndEpoch(ex, read, claimIDPtr, n, counted.BinID, counted.DeltaEpoch,
					actor, at)
			})
		if !ok {
			// Logged by countAtRow: superseded, refused or failed, nothing written.
			return nil
		}
		remaining = n
	default:
		landed, err := e.setSeatCountLocked(processes.CarrierOf(rt), claimIDPtr, counted.UOPRemaining, counted.BinID, counted.DeltaEpoch, actor)
		if err != nil {
			log.Printf("record_count: set runtime for node %d: %v", nodeID, err)
		}
		if err == nil && !landed {
			// Core took the count for the carrier it names; the seat holds
			// another, so it has no new number to show.
			e.logRefusedCartWrite("Record Count", nodeID, node.CoreNodeName, fmt.Sprintf("bin %d", counted.BinID), "")
			return nil
		}
	}
	log.Printf("record_count: node %s bin %d expected=%d actual=%d actor=%s discrepancy=%t",
		node.CoreNodeName, counted.BinID, counted.Expected, counted.UOPRemaining, actor, counted.Discrepancy)

	e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{
		ProcessNodeID: nodeID,
		CoreNodeName:  node.CoreNodeName,
		BinID:         counted.BinID,
		NewRemaining:  remaining,
		Actor:         actor,
	}})
	return nil
}

// declareCount sends the count to Core and answers Core's reply, with the seat
// after the answer and the log's head the count was asked at (at), where Core
// declares it: its reply and its announcement (naming the row) land at it
// (countAtRow), the second finding the first's row and writing nothing. It says
// when it was pressed, which Core holds against a count made at Core. The
// count names the carrier the tile showed (boardBinID), refused by Core when
// another stands there, and its generation: the seat's when the seat holds it
// (seatEpoch), else the tile's (boardEpoch). A refusal for an ended generation
// carries the current stamp: the seat adopts it (HandleBinEpochRefresh) and
// asks once more; a second goes to the screen as Core's sentence.
func (e *Engine) declareCount(nodeID int64, coreNode string, rt *processes.RuntimeState, actualUOP int, actor string) (*BinCountResponse, *processes.RuntimeState, stationlog.Ref, error) {
	binID := e.boardBinID(coreNode)
	pressed := clock.Now().UTC()
	req := protocol.BinCountRequest{NodeName: coreNode, BinID: binID, Epoch: seatEpoch(rt, binID),
		ActualUOP: actualUOP, Actor: actor, PressedAt: &pressed}
	if req.Epoch == 0 {
		req.Epoch = e.boardEpoch(coreNode, binID)
	}
	row, err := e.pressRow(nil)
	if err != nil {
		log.Printf("record count at %s: %v", coreNode, err)
	}
	req.LogEra, req.LogID = row.LogEra, row.LogID
	if rt != nil {
		req.Gen = rt.ActiveBinEpoch
	}
	// Every refusal redraws the node from Core's rows before anything else.
	counted, err := e.sendCount(nodeID, req)
	err = e.refused(err)
	var refused *CoreRefusal
	if errors.As(err, &refused) && refused.EpochRefresh != nil {
		e.HandleBinEpochRefresh(*refused.EpochRefresh)
		if fresh, rerr := e.db.GetProcessNodeRuntime(nodeID); rerr == nil && fresh != nil {
			rt = fresh
		}
		req.Epoch = refused.EpochRefresh.Epoch
		counted, err = e.sendCount(nodeID, req)
		err = e.refused(err)
	}
	return counted, rt, stationlog.Ref{Era: row.LogEra, ID: row.LogID}, err
}

// pressRow is the row a press made now is made at, for what Core declares for it.
// count is the count the press brings, nil for none: what the station's rows
// after it have moved its bin by goes on it (Since), read with that row, so the
// two agree. Two statements, one with no count.
// PIN: TestPress_TheRowItWasPressedAtGoesWithIt
func (e *Engine) pressRow(count *protocol.CarriedCount) (row protocol.PressRow, err error) {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	head, err := stationlog.Head(e.db.DB)
	if err != nil {
		return row, fmt.Errorf("read the station log's head: %w", err)
	}
	if count != nil && count.LogEra != 0 { // one that names no row has none to read from
		at := stationlog.Ref{Era: count.LogEra, ID: count.LogID}
		if count.Since, err = stationlog.CartPartsAfter(e.db.DB, count.BinID, at); err != nil {
			return row, fmt.Errorf("read what was used of the bin since its count: %w", err)
		}
	}
	return protocol.PressRow{LogEra: head.Era, LogID: head.ID}, nil
}

// countWaiting is the count at coreNode Core has not answered, as it was asked,
// marked as asked again: the CLEAR or PUSH that takes its place there brings it
// to Core (pressRow). Whether it is of that press's bin is Core's to say. nil
// for none.
// PIN: TestPress_AClearOrAPushBringsTheCountItReplaces
func (e *Engine) countWaiting(coreNode string) *protocol.CarriedCount {
	e.asks.mu.Lock()
	defer e.asks.mu.Unlock()
	last := e.asks.presses[coreNode]
	if last == nil || last.press.answered || last.press.count == nil {
		return nil
	}
	count := *last.press.count
	count.Again = true
	return &count
}

// seatEpoch is the generation the seat holds for binID: the seat's own when it
// holds that carrier, else 0, which asserts nothing.
func seatEpoch(rt *processes.RuntimeState, binID int64) int64 {
	if rt == nil || binID == 0 || rt.ActiveBinID == nil || *rt.ActiveBinID != binID {
		return 0
	}
	return rt.ActiveBinEpoch
}

// sendCount is the count's one send: a press (askPress), refused when Core does
// not answer that kind. Past AskWait the count is out, and the corrected number
// reaches the seat by Core's own UOPAdjustment broadcast, which the count
// enqueues in its transaction, so a late yes needs no applier of its own.
func (e *Engine) sendCount(nodeID int64, req protocol.BinCountRequest) (*BinCountResponse, error) {
	a, _, err := e.askPress(nodeID, protocol.AskBinCount, req)
	if err != nil {
		return nil, err
	}
	return askInto[BinCountResponse](a)
}
