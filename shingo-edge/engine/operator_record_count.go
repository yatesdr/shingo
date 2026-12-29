package engine

import (
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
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
			return processes.SetRuntimeClaimCountAndEpoch(ex, read, claimIDPtr, counted.UOPRemaining, counted.BinID, counted.DeltaEpoch, actor)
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
				return processes.SetRuntimeClaimCountAndEpoch(ex, read, claimIDPtr, n, counted.BinID, counted.DeltaEpoch, actor)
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
// (countAtRow), the second finding the first's row and writing nothing. The
// count names the carrier the tile showed (boardBinID), refused by Core when
// another stands there, and, when the seat holds it, its generation
// (seatEpoch). A refusal for an ended generation carries the current stamp:
// the seat adopts it as a bin epoch refresh does (HandleBinEpochRefresh) and
// asks once more; a second goes to the screen as Core's sentence (a carrier
// whose generation keeps moving is not one to count blind).
func (e *Engine) declareCount(nodeID int64, coreNode string, rt *processes.RuntimeState, actualUOP int, actor string) (*BinCountResponse, *processes.RuntimeState, stationlog.Ref, error) {
	binID := e.boardBinID(coreNode)
	req := protocol.BinCountRequest{NodeName: coreNode, BinID: binID, Epoch: seatEpoch(rt, binID),
		ActualUOP: actualUOP, Actor: actor}
	e.countMu.Lock()
	head, err := stationlog.Head(e.db.DB)
	e.countMu.Unlock()
	if err != nil {
		log.Printf("record count at %s: the station log's head: %v", coreNode, err)
		head = stationlog.Ref{}
	}
	req.LogEra, req.LogID = head.Era, head.ID
	if rt != nil {
		req.Gen = rt.ActiveBinEpoch
	}
	// Every refusal redraws the node from Core's rows before anything else.
	counted, err := e.sendCount(req)
	err = e.refused(err)
	var refused *CoreRefusal
	if errors.As(err, &refused) && refused.EpochRefresh != nil {
		e.HandleBinEpochRefresh(*refused.EpochRefresh)
		if fresh, rerr := e.db.GetProcessNodeRuntime(nodeID); rerr == nil && fresh != nil {
			rt = fresh
		}
		req.Epoch = refused.EpochRefresh.Epoch
		counted, err = e.sendCount(req)
		err = e.refused(err)
	}
	return counted, rt, head, err
}

// seatEpoch is the generation the seat holds for binID: the seat's own when it
// holds that carrier, else 0, which asserts nothing.
func seatEpoch(rt *processes.RuntimeState, binID int64) int64 {
	if rt == nil || binID == 0 || rt.ActiveBinID == nil || *rt.ActiveBinID != binID {
		return 0
	}
	return rt.ActiveBinEpoch
}

// sendCount is the count's one send: an ask (protocol.AskBinCount), refused
// when Core does not answer that kind. ErrAskPending when Core has not
// answered within AskWait: the count is out, and Core's answer, when it comes,
// redraws the tile from its rows; the corrected number reaches the seat by
// Core's own UOPAdjustment broadcast, which the count enqueues in its
// transaction, so the late answer needs no applier of its own.
func (e *Engine) sendCount(req protocol.BinCountRequest) (*BinCountResponse, error) {
	return askOrRefuse[BinCountResponse](e, protocol.AskBinCount, req)
}
