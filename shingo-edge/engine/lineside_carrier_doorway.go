// lineside_carrier_doorway.go — the one way the Edge records what carrier is
// standing on a node.

package engine

import (
	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// recordLinesideCarrier is the doorway for the lineside identity, the carrier
// standing on a node (process_node_runtime_states.lineside_payload_code): every
// write should come through it (or its In and Undoably forms) and name its
// source. A count never reaches it, because a count is about parts. An
// operator's answer is recorded like any other: on a manual load no envelope
// arrives ahead of the person. An unknown carrier clears the field, since a
// held-over identity is a confident wrong answer about the next occupant. The
// row keeps the payload, whether it is an answer (lineside_payload_known), who
// said so and when; the known bit lets binAtNode (RuntimeState.SeatPart) and
// the changeover planner's NodeState tell a known empty from an unread node.
// PIN: TestRecordBinCount_DoesNotReAimTheCarrier, TestRecordResidentCarrier_OperatorAuthorshipIsFirstClass, TestRecordResidentCarrier_UnknownClearsRatherThanHoldsOver
func (e *Engine) recordLinesideCarrier(nodeID int64, nodeName string, carrier domain.LinesideCarrier, src domain.CarrierSource) {
	payload, known := carrier.Recorded()
	if err := e.db.SetProcessNodeRuntimeLinesidePayload(nodeID, string(payload), known, string(src)); err != nil {
		e.logFn("lineside carrier: record node=%d (%s) source=%s: %v", nodeID, nodeName, src, err)
		return
	}
	switch {
	case !known && payload != "":
		e.debugFn("lineside carrier: node=%d (%s) assumed %s, source=%s", nodeID, nodeName, payload, src)
	case !known:
		e.debugFn("lineside carrier: node=%d (%s) cleared, source=%s", nodeID, nodeName, src)
	case payload == "":
		e.debugFn("lineside carrier: node=%d (%s) is empty, source=%s", nodeID, nodeName, src)
	default:
		e.debugFn("lineside carrier: node=%d (%s) is %s, source=%s", nodeID, nodeName, payload, src)
	}
}

// recordLinesideCarrierUndoably is the doorway for a write made ahead of the
// step it describes (a LOAD's part before the L1's confirm): it records
// carrier and returns the write's undo (nil when nothing was written), which
// puts back the identity it replaced unless one was written since.
// PIN: TestRecordLinesideCarrierUndoably_PutsBackOnlyWhatItWrote
func (e *Engine) recordLinesideCarrierUndoably(nodeID int64, nodeName string, carrier domain.LinesideCarrier, src domain.CarrierSource) (undo func()) {
	payload, known := carrier.Recorded()
	was, wrote, err := processes.SwapRuntimeLinesidePayload(e.db.DB, nodeID, string(payload), known, string(src))
	if err != nil {
		e.logFn("lineside carrier: record node=%d (%s) source=%s: %v", nodeID, nodeName, src, err)
		return nil
	}
	e.debugFn("lineside carrier: node=%d (%s) is %s (known=%v), source=%s", nodeID, nodeName, payload, known, src)
	return func() {
		put, err := processes.RestoreRuntimeLinesidePayload(e.db.DB, nodeID, was, wrote)
		switch {
		case err != nil:
			e.logFn("lineside carrier: put back node=%d (%s) %q from %s: %v", nodeID, nodeName, was.Code, was.Source, err)
		case put:
			e.debugFn("lineside carrier: node=%d (%s) put back to %q from %s", nodeID, nodeName, was.Code, was.Source)
		default:
			e.debugFn("lineside carrier: node=%d (%s) not put back: written since", nodeID, nodeName)
		}
	}
}

// recordLinesideCarrierIn is the doorway on a caller's transaction, for an
// identity write that must land with a seat write or not at all. It logs
// nothing: the caller logs after its commit.
func (e *Engine) recordLinesideCarrierIn(ex processes.DBTX, nodeID int64, carrier domain.LinesideCarrier, src domain.CarrierSource) error {
	payload, known := carrier.Recorded()
	return processes.SetRuntimeLinesidePayload(ex, nodeID, string(payload), known, string(src))
}

// chargeNaming is write, a charge to the seat's bound cart, then the cart
// recorded as part, known, from the stroke (CarrierFromStroke), on write's
// handle (recordLinesideCarrierIn): a produce stroke filling an empty of
// another part (RuntimeState.EmptyOfAnotherPart). A refused or failed write
// records nothing.
// PIN: TestProduceStroke_AnEmptyBinOfAnotherPartTakesTheClaimsPart, TestFlipCarry_AnEmptyBinOfAnotherPartTakesTheCarriedPart
func (e *Engine) chargeNaming(nodeID int64, part string, write func(processes.DBTX) (bool, error)) func(processes.DBTX) (bool, error) {
	return func(ex processes.DBTX) (bool, error) {
		if ok, err := write(ex); err != nil || !ok {
			return ok, err
		}
		return true, e.recordLinesideCarrierIn(ex, nodeID, domain.KnownCarrier(domain.LinesidePayloadCode(part)),
			domain.CarrierFromStroke)
	}
}

// recordBoundCarrier is the doorway at a bind: what the bind knows (carrier,
// from src), or, when it could not say, the part the position's active claim
// names, recorded as assumed (CarrierAssumed), so the seat reads the part its
// cart was bound under for its whole stay and a style flip moves nothing. A
// consume claim that names a part, not a loader's, is assumed; a produce
// seat's carrier is an empty being filled, and a seat with no such claim stays
// unknown. Cost: +0 on a bind that knows its part; the runtime row and its
// claim (two statements) on one that does not.
// PIN: TestCarrierBound_ByAdjustmentIsTheClaimsPartAssumed
func (e *Engine) recordBoundCarrier(node *processes.Node, carrier domain.LinesideCarrier, src domain.CarrierSource) {
	if !carrier.Known() {
		if rt, err := e.db.GetProcessNodeRuntime(node.ID); err == nil {
			carrier, src = boundCarrier(e.db.DB, rt, carrier, src)
		}
	}
	e.recordLinesideCarrier(node.ID, node.CoreNodeName, carrier, src)
}

// recordBoundCarrierIn is recordBoundCarrier on the landing's transaction
// (countDB), with rt the seat as read under countMu before it (the bind moves
// no claim). It logs nothing: the landing logs after its commit. Caller holds
// countMu.
// PIN: TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing
func (e *Engine) recordBoundCarrierIn(nodeID int64, rt *processes.RuntimeState, carrier domain.LinesideCarrier, src domain.CarrierSource) error {
	carrier, src = boundCarrier(e.countDB(), rt, carrier, src)
	return e.recordLinesideCarrierIn(e.countDB(), nodeID, carrier, src)
}

// boundCarrier is what a bind records: carrier, from src, when it knows its
// part, else the part of the consume claim rt points at, assumed
// (CarrierAssumed); unknown for none, a loader's, or a claim naming no part.
func boundCarrier(ex processes.DBTX, rt *processes.RuntimeState, carrier domain.LinesideCarrier, src domain.CarrierSource) (domain.LinesideCarrier, domain.CarrierSource) {
	if carrier.Known() || rt == nil || rt.ActiveClaimID == nil {
		return carrier, src
	}
	claim, err := processes.GetClaim(ex, *rt.ActiveClaimID)
	if err != nil || claim == nil || claim.Role != protocol.ClaimRoleConsume || claim.IsLoaderNode() || claim.PayloadCode == "" {
		return carrier, src
	}
	return domain.AssumedCarrier(domain.LinesidePayloadCode(claim.PayloadCode)), domain.CarrierAssumed
}
