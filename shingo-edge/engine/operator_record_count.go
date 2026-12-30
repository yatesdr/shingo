package engine

import (
	"errors"
	"fmt"
	"log"

	"shingo/protocol"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// RecordBinCount is the operator correcting the count on the carrier their tile
// drew (seen: at a line the seat's bin, at a window the one standing there), and
// telling Core first (declareCount), which records it and announces it to every
// station; a refusal writes nothing and goes to the screen. The seat is written
// from Core's reply while it holds the carrier: at the log row the ask named,
// rebased by the seat's rows after it (countAtRow); as stated where the reply is
// fenced (Core did not count it at a row), dropping the seat's hold. Any other as
// is with Core's stamp (catching up a generation), refused when the seat holds
// another carrier. It starts no new generation: a count fixes a number inside the
// carrier's current life.
// PIN: TestRecordBinCount_DeclaresToCoreAndTakesTheAnswerBack, TestRecordBinCount_WritesNothingLocallyWhenCoreRefuses
// PIN: TestLineCount_TheCountIsRebasedByTheDrawsAfterItsRow, TestCount_ACountWithNoRowIsWrittenAsStated
func (e *Engine) RecordBinCount(nodeID int64, seen ordermgr.SeenBin, actualUOP int, actor string) error {
	if actualUOP < 0 {
		return fmt.Errorf("count must be 0 or more")
	}
	node, rt, claim, err := e.loadActiveNode(nodeID)
	if err != nil {
		return err
	}
	if err := e.drewNoBin(node, seen); err != nil {
		return err
	}
	counted, p, err := e.declareCount(nodeID, node.CoreNodeName, rt, seen, actualUOP, actor)
	if err != nil {
		return tapError("record count", err)
	}
	if p.act != nil {
		return nil // its answer set the seat (applyCount)
	}
	at := pressedAt{node: node, seat: rt, claim: claim}
	// Logged by countAtRow where it does not land. Core took the count for the bin it
	// names; a seat that holds another, or a later count of it, has no new number to
	// show.
	if landed, remaining, _ := e.countAtRow(personsCount(at, counted, p.row, actor)); landed {
		sayCounted(e, at, counted, remaining, actor)
	}
	return nil
}

// personsCount is Core's reply to a person's count on its way to the seat, at row,
// or as stated where the reply is fenced: Core did not count it at a row.
func personsCount(at pressedAt, counted *BinCountResponse, row stationlog.Ref, actor string) coreCount {
	rt, fenced := at.seat, counted.AsOfNet != nil
	if fenced {
		row = stationlog.Ref{}
	}
	c := coreCount{node: at.node, writer: "Record Count", CoreCount: processes.CoreCount{Seat: processes.CarrierOf(rt),
		Claim: persistedClaimID(at.claim), Bin: counted.BinID, Epoch: counted.DeltaEpoch, Count: counted.UOPRemaining, At: row,
		By: actor, Onto: processes.OntoRead}}
	holds := rt != nil && rt.ActiveBinID != nil && *rt.ActiveBinID == counted.BinID
	if holds && (row != (stationlog.Ref{}) || fenced && rt.ActiveBinEpoch == counted.DeltaEpoch) {
		c.ends = byRecount
	}
	return c
}

// sayCounted logs a person's count the seat has taken, and has the boards show it.
func sayCounted(e *Engine, at pressedAt, counted *BinCountResponse, remaining int, actor string) {
	log.Printf("record_count: node %s bin %d expected=%d actual=%d actor=%s discrepancy=%t",
		at.node.CoreNodeName, counted.BinID, counted.Expected, counted.UOPRemaining, actor, counted.Discrepancy)
	e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{ProcessNodeID: at.node.ID,
		CoreNodeName: at.node.CoreNodeName, BinID: counted.BinID, NewRemaining: remaining, Actor: actor}})
}

// applyCount is the applier of a count. A refusal for an ended generation carries
// the bin's current one: the seat adopts it, as from a bin epoch refresh, and the
// count is not asked again (declareCount). The yes to an ask is written by the tap
// that waits, or by Core's announcement of the count; an act's goes to the seat with
// the row of its answer (actAnswer).
func applyCount(e *Engine, a *protocol.EdgeAnswer, _ *seatAsk, p *press) {
	counted, err := askInto[BinCountResponse](a)
	if err != nil {
		var r *CoreRefusal
		if errors.As(err, &r) && r.EpochRefresh != nil {
			e.HandleBinEpochRefresh(*r.EpochRefresh)
		}
		return
	}
	if p == nil || p.answer == nil {
		return
	}
	at, err := whereTapped(e, p)
	if err != nil {
		p.said = fmt.Errorf("Core counted it, and the station has no node for %s: %w", p.NodeName, err)
		return
	}
	counted.AsOfNet = nil // an act's number is as of the row its answer names
	if p.answer.takes(e, at, personsCount(at, counted, p.row, p.count.Actor)) {
		p.answer.say = func(remaining int) { sayCounted(e, at, counted, remaining, p.count.Actor) }
	}
}

// declareCount sends the count to Core and answers Core's reply, with the press it
// was: that has the row of the log it was made at, the head as an ask was sent, or
// its own row. Core declares it there: its reply and its announcement (naming the row) land at it
// (countAtRow), the second finding the first's row and writing nothing. A refusal for an ended
// generation carries the current stamp, which the seat adopts (HandleBinEpochRefresh); the count is
// not asked again under it, since the number was read off the load that ended.
// PIN: TestWrites_CountFromAnEndedGenerationIsRefusedAndTheSeatAdopts
func (e *Engine) declareCount(nodeID int64, coreNode string, rt *processes.RuntimeState, seen ordermgr.SeenBin, actualUOP int, actor string) (*BinCountResponse, *press, error) {
	req := protocol.BinCountRequest{NodeName: coreNode, BinID: seen.ID, Epoch: seen.Epoch, ActualUOP: actualUOP, Actor: actor}
	// Every refusal redraws the node from Core's rows before anything else.
	counted, p, err := e.sendCount(nodeID, &req, func() (stationlog.Ref, error) {
		at, err := e.pressRow()
		if err != nil {
			log.Printf("record count at %s: %v", coreNode, err)
		}
		req.LogEra, req.LogID = at.Era, at.ID
		if rt != nil {
			req.Gen = rt.ActiveBinEpoch
		}
		return at, nil
	})
	err = e.refused(err)
	var refused *CoreRefusal
	if errors.As(err, &refused) && refused.EpochRefresh != nil {
		e.HandleBinEpochRefresh(*refused.EpochRefresh)
	}
	return counted, p, err
}

// pressRow is the row a press made now is made at: the log's head, under the count
// lock, so each stroke is on one side of it. One statement.
// PIN: TestPressCount_TheSeatTakesItAtThePressesRow
func (e *Engine) pressRow() (stationlog.Ref, error) {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	head, err := stationlog.Head(e.db.DB)
	if err != nil {
		return stationlog.Ref{}, fmt.Errorf("read the station log's head: %w", err)
	}
	return head, nil
}

// sendCount is the count's one send: a press (askPress), refused when Core does
// not answer that kind, and the press it was. Past AskWait the count is out,
// and the corrected number reaches the seat by Core's own UOPAdjustment broadcast,
// which the count enqueues in its transaction, so a late yes needs no applier of its
// own.
func (e *Engine) sendCount(nodeID int64, req *protocol.BinCountRequest, asked func() (stationlog.Ref, error)) (*BinCountResponse, *press, error) {
	a, p, err := askPress(e, nodeID, protocol.AskBinCount, req, asked)
	if err != nil {
		return nil, nil, err
	}
	counted, err := askInto[BinCountResponse](a)
	return counted, p, err
}
