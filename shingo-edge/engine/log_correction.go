package engine

import (
	"database/sql"
	"errors"
	"log"

	"shingo/protocol"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// correctionActor names Core's correction as the writer of a count on the
// board's refresh (UOPAdjustedEvent.Actor).
const correctionActor = "core:correction"

// HandleLogCorrection takes one of Core's corrections of a seat
// (protocol.SubjectLogCorrection) under countMu, as a row of the log in the
// transaction of what it sets (stationlog.TakeCorrection says what each
// sets). An applied count refreshes the board (EventUOPAdjusted). A seat
// correction the seat differs from (seatHolds, read in that transaction:
// correctedSeatHolds) asks the seat repair (askCorrectedSeat), whose answer
// and landing set the seat; the correction itself sets none.
// PIN: TestLogCorrection_ACopyWritesNothing, TestLogCorrection_NeverLiftsAStop
// PIN: TestLogCorrection_ASeatCorrectionAsksTheSeatRepair, TestLogCorrection_WaitsForTheCountLock
func (e *Engine) HandleLogCorrection(_ *protocol.Envelope, c *protocol.LogCorrection) {
	var t stationlog.Taken
	var err error
	underCount(e, func() {
		t, err = stationlog.TakeCorrection(e.db.DB, *c, correctedSeatHolds(c.Cart))
		if t.Outcome == stationlog.CorrectionApplied {
			e.asks.noteCounted(t.Seat, stationlog.Ref{})
		}
	})
	switch {
	case err != nil:
		log.Printf("log correction: %s correction %d at %s as of %d/%d not taken: %v", c.Kind, c.ID, c.Node,
			c.AsOfEra, c.AsOf, err)
		return
	case t.Repeat:
		e.debugFn("log correction: %s correction %d at %s as of %d/%d is one already taken — nothing written",
			c.Kind, c.ID, c.Node, c.AsOfEra, c.AsOf)
		return
	}
	log.Printf("log correction: %s correction %d at %s (cart %d) as of %d/%d: %s at seat %d (row %d/%d)", c.Kind,
		c.ID, c.Node, c.Cart, c.AsOfEra, c.AsOf, t.Outcome, t.Seat, t.Row.Era, t.Row.ID)
	switch t.Outcome {
	case stationlog.CorrectionApplied:
		log.Printf("log correction: seat %d at %s: bin %d set to %d (Core's %d as of %d/%d, %+d of the seat's own since)",
			t.Seat, c.Node, c.Cart, t.Count, *c.Count, c.AsOfEra, c.AsOf, t.Parts)
		e.Events.Emit(Event{Type: EventUOPAdjusted, Payload: UOPAdjustedEvent{ProcessNodeID: t.Seat,
			CoreNodeName: c.Node, BinID: c.Cart, NewRemaining: t.Count, Actor: correctionActor}})
	case stationlog.CorrectionDiffers:
		e.askCorrectedSeat(t.Seat, c)
	}
}

// correctedSeatHolds reads, on the correction's transaction, whether a seat
// holds cart as Core's seat correction names it (0 for none): seatHolds over
// the seat as it is, a seat with no runtime row holding nothing.
func correctedSeatHolds(cart int64) func(*sql.Tx, int64) (bool, error) {
	return func(tx *sql.Tx, seat int64) (bool, error) {
		rt, err := processes.GetRuntime(tx, seat)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			rt = nil
		case err != nil:
			return false, err
		}
		return seatHolds(seatSawOf(rt), cart), nil
	}
}

// askCorrectedSeat asks the seat repair at once about seat, which still
// differs from the cart Core's seat correction c names, as askDeliveredSeat
// does for a delivery not bound: Core said so, so no compare and no
// confirmations are waited for. The ask names what the seat holds now; the
// answer applies only over that (applySeatRepair, landRepair). Nothing while
// Core does not answer the seat repair.
func (e *Engine) askCorrectedSeat(seat int64, c *protocol.LogCorrection) {
	if !e.CoreAnswers(protocol.AskSeatRepair) {
		log.Printf("log correction: seat %d at %s differs from Core's %s, and Core does not answer the seat repair — "+
			"nothing asked", seat, c.Node, cartText(c.Cart))
		return
	}
	rt, err := e.db.GetProcessNodeRuntime(seat)
	if err != nil || rt == nil {
		log.Printf("log correction: read seat %d at %s to ask the seat repair: %v", seat, c.Node, err)
		return
	}
	e.askSeatRepair(&seatAsk{nodeID: seat, node: c.Node, saw: seatSawOf(rt), core: c.Cart})
}
