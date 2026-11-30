package engine

import (
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// RecordBinCount is the operator at the line correcting the count on the
// carrier in front of them, and telling Core. The count goes to Core first
// (declareCount): Core owns what a carrier is, records the correction, clears
// the go-count-this flag and enqueues the corrected number to every station;
// a refusal writes nothing here and goes to the screen. The seat is then
// written from Core's reply, not the operator's input: rebased as the
// broadcast will be when the carrier is bound here at the reply's generation
// (fencedCount), else as is with Core's stamp, which also catches up a
// generation this station fell behind on. It starts no new generation: a
// count fixes a number inside the carrier's current life.
// PIN: TestRecordBinCount_DeclaresToCoreAndTakesTheAnswerBack, TestRecordBinCount_WritesNothingLocallyWhenCoreRefuses
func (e *Engine) RecordBinCount(nodeID int64, actualUOP int, actor string) error {
	if actualUOP < 0 {
		return fmt.Errorf("count must be 0 or more")
	}
	node, rt, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}
	counted, rt, err := e.declareCount(nodeID, node.CoreNodeName, rt, actualUOP, actor)
	if err != nil {
		return fmt.Errorf("record count: %w", err)
	}

	fenceAdj := protocol.UOPAdjustment{
		BinID: counted.BinID, CoreNodeName: node.CoreNodeName, NewRemaining: counted.UOPRemaining,
		Epoch: counted.DeltaEpoch, Actor: actor,
		AsOfNet: counted.AsOfNet, AsOfSeq: counted.AsOfSeq, AsOfStation: counted.AsOfStation,
	}
	remaining := counted.UOPRemaining
	// claim.ID is 0 for a synthesized Core-loader claim — pass nil, not a 0 FK.
	var claimIDPtr *int64
	if claim != nil && claim.ID != 0 {
		claimIDPtr = &claim.ID
	}
	handled, applied, rebased := e.fencedCount(nodeID, rt, fenceAdj)
	switch {
	case applied:
		remaining = rebased
	case handled:
		// Refused or failed (logged by fencedCount): nothing was written, so
		// there is no new number to show.
		return nil
	default:
		if err := e.setSeatCountLocked(nodeID, claimIDPtr,
			counted.UOPRemaining, counted.BinID, counted.DeltaEpoch); err != nil {
			log.Printf("record_count: set runtime for node %d: %v", nodeID, err)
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
// as it stands after the answer. The count names the carrier the operator saw
// on the tile (boardBinID), which Core refuses when another stands there, and,
// when the seat holds that carrier, the seat's generation (seatEpoch). A
// refusal for an ended generation carries the current stamp: the seat adopts
// it as a bin epoch refresh does (HandleBinEpochRefresh) and the count is sent
// once more under it. A second refusal goes to the screen as Core's sentence:
// a carrier whose generation keeps moving is not one to count blind.
func (e *Engine) declareCount(nodeID int64, coreNode string, rt *processes.RuntimeState, actualUOP int, actor string) (*BinCountResponse, *processes.RuntimeState, error) {
	binID := e.boardBinID(coreNode)
	req := protocol.BinCountRequest{NodeName: coreNode, BinID: binID, Epoch: seatEpoch(rt, binID),
		ActualUOP: actualUOP, Actor: actor}
	// Every refusal redraws the node from Core's rows before anything else.
	counted, err := e.sendCount(req)
	err = e.refused(err)
	var refused *CoreRefusal
	if !errors.As(err, &refused) || refused.EpochRefresh == nil {
		return counted, rt, err
	}
	e.HandleBinEpochRefresh(*refused.EpochRefresh)
	if fresh, rerr := e.db.GetProcessNodeRuntime(nodeID); rerr == nil && fresh != nil {
		rt = fresh
	}
	req.Epoch = refused.EpochRefresh.Epoch
	counted, err = e.sendCount(req)
	return counted, rt, e.refused(err)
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
