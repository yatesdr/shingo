// consume_stroke.go: a consume stroke charges the cart of its part standing at
// the position, or is logged against the position and the part.

package engine

import (
	"log"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// chargeOrLog applies one consume stroke's draw (what the pile did not take)
// to the seat as rt holds it, as the count rule decides it (chargeOrLogOnce).
// A cart of the stroke's part standing there is charged, into the negative if
// the count goes there. With none (the seat empty, a cart released at 0, a
// cart recorded as another part) the stroke is logged, its draw row its
// record (logNoCart): no hold, no replay; the next cart lands at its full
// count. Both name the seat as read; a seat changed since refuses, and the
// stroke re-reads it once and applies to it as it is.
// Returns that seat and the charge (0 when logged). Caller holds countMu.
// PIN: TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull, TestPinNoCart_AStrokePastZeroAndTheReleaseRecordsIt
func (e *Engine) chargeOrLog(node *processes.Node, rt *processes.RuntimeState, claim *processes.NodeClaim, tick tickScope,
	input int) (*processes.RuntimeState, int) {
	for attempt := 0; ; attempt++ {
		charged, written := e.chargeOrLogOnce(node, rt, claim, tick, input)
		if written {
			return rt, charged
		}
		if attempt == 1 {
			log.Printf("counter delta: node %s: the seat changed twice under the count lock; %d not charged or logged",
				node.CoreNodeName, input)
			return rt, 0
		}
		fresh, err := processes.GetRuntime(e.countDB(), node.ID)
		if err != nil || fresh == nil {
			log.Printf("counter delta: node %s: the seat changed since the tick read it and cannot be re-read (%v); %d not charged or logged",
				node.CoreNodeName, err, input)
			return rt, 0
		}
		rt = fresh
	}
}

// chargeOrLogOnce is one attempt of chargeOrLog on the seat as rt holds it:
// the count rule decides the stroke (protocol.Stroke, a consume stroke of
// input pieces), and the arm's writer writes it: the cart's charge, or the
// stroke logged, then the stroke's draw (drawRow) once it has landed. written
// is false only when the seat refused the write (it changed since rt was
// read); a failed statement is logged, counts as written, as the charge has,
// and fails the open count.
func (e *Engine) chargeOrLogOnce(node *processes.Node, rt *processes.RuntimeState, claim *processes.NodeClaim, tick tickScope,
	input int) (charged int, written bool) {
	in := consumeStroke(e.asks.loading(rt), claim, input)
	out := protocol.Stroke(in)
	charged, written = e.consumeArm(node, processes.SeatAsReadOf(rt), tick, in, out)
	if written {
		e.drawRow(node, in, out)
	}
	return charged, written
}

// consumeArm writes one consume stroke's outcome (out, of in) on the seat as
// read: the cart's charge, or the stroke logged (chargeOrLogOnce).
func (e *Engine) consumeArm(node *processes.Node, seat processes.SeatAsRead, tick tickScope, in protocol.StrokeInput,
	out protocol.StrokeOutcome) (charged int, written bool) {
	switch out.Kind {
	case protocol.StrokeCharged:
		ok, err := processes.ChargeSeatUOP(e.countDB(), -out.Charge, false, seat)
		if err != nil {
			log.Printf("update UOP for node %d: %v", node.ID, err)
			e.countFailed(err)
			return out.Charge, true
		}
		if !ok {
			return 0, false
		}
		return out.Charge, true
	case protocol.StrokeNoCart:
		ok, err := e.logNoCart(node, out.Logged, seat)
		if err != nil {
			log.Printf("counter delta: node %s: %d of part %q not logged: %v", node.CoreNodeName, out.Logged, in.Part, err)
			e.countFailed(err)
			return 0, true
		}
		return 0, ok
	}
	return 0, true
}

// consumeStroke is the rule's input for a consume stroke of input pieces at
// the seat rt read (claimStroke). The role is consume whatever the claim says:
// this is the consume seat's arm.
func consumeStroke(rt *processes.RuntimeState, claim *processes.NodeClaim, input int) protocol.StrokeInput {
	in := claimStroke(claim, rt, input)
	in.Role = protocol.ClaimRoleConsume
	return in
}

// cartOfThePart reports whether a cart of the stroke's part stands at the
// seat, the rule's answer for a consume stroke there (consumeStroke): bound,
// and not recorded as a part the claim does not take, known or assumed at its
// bind. A released cart, at any count, is charged until its lift.
func cartOfThePart(rt *processes.RuntimeState, claim *processes.NodeClaim) bool {
	return protocol.Stroke(consumeStroke(rt, claim, 1)).Kind == protocol.StrokeCharged
}
