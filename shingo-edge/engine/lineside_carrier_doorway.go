// lineside_carrier_doorway.go — the one way the Edge records what carrier is
// standing on a node.

package engine

import (
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// recordLinesideCarrier is the doorway for the lineside identity, the carrier
// standing on a node (process_node_runtime_states.lineside_payload_code): every
// write should come through here or recordLinesideCarrierIn and name its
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

// recordLinesideCarrierIn is the doorway on a caller's transaction, for an
// identity write that must land with a seat write or not at all. It logs
// nothing: the caller logs after its commit.
func (e *Engine) recordLinesideCarrierIn(ex processes.DBTX, nodeID int64, carrier domain.LinesideCarrier, src domain.CarrierSource) error {
	payload, known := carrier.Recorded()
	return processes.SetRuntimeLinesidePayload(ex, nodeID, string(payload), known, string(src))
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
		if part := e.assumedPartAt(node.ID); part != "" {
			carrier, src = domain.AssumedCarrier(domain.LinesidePayloadCode(part)), domain.CarrierAssumed
		}
	}
	e.recordLinesideCarrier(node.ID, node.CoreNodeName, carrier, src)
}

// assumedPartAt is the part a cart no source could name is assumed to be: the
// part of the consume claim the seat's runtime points at, "" for none, a
// loader's, or a claim naming no part.
func (e *Engine) assumedPartAt(nodeID int64) string {
	rt, err := e.db.GetProcessNodeRuntime(nodeID)
	if err != nil || rt == nil || rt.ActiveClaimID == nil {
		return ""
	}
	claim, err := e.db.GetStyleNodeClaim(*rt.ActiveClaimID)
	if err != nil || claim == nil || claim.Role != protocol.ClaimRoleConsume || claim.IsLoaderNode() {
		return ""
	}
	return claim.PayloadCode
}

// carrierRecordSaid says where a seat's recorded carrier came from, in the
// words of the act that recorded it: "from the delivery", "by the operator",
// "from Core's record of the bin", "assumed at its bind"; "" for a source no
// person would recognise.
func carrierRecordSaid(rt *processes.RuntimeState) string {
	switch domain.CarrierSource(rt.LinesideSource) {
	case domain.CarrierFromLanding, domain.CarrierFromDelivery:
		return "from the delivery"
	case domain.CarrierFromOperator:
		return "by the operator"
	case domain.CarrierFromReconcile:
		return "from Core's record of the bin"
	case domain.CarrierAssumed:
		return "assumed at its bind"
	}
	return ""
}

// recordedAs is "recorded as P (said)": what a seat's recorded carrier is
// recorded as, an empty one as empty, and where the record came from when said
// names it.
func recordedAs(rt *processes.RuntimeState, said string) string {
	part := string(rt.LinesidePayloadCode)
	if part == "" {
		part = "empty"
	}
	if said == "" {
		return "recorded as " + part
	}
	return fmt.Sprintf("recorded as %s (%s)", part, said)
}
