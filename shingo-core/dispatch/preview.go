package dispatch

import "shingo/protocol"

// DropoffCapacityPreview is the read-only answer to whether a delivery node
// would accept a fresh order now. It renders the gate's answer rather than
// mirroring it: CheckDropoffCapacity returns (bool, CapacityBlock{Cause,
// Params}), and this carries Blocked plus a sentence formatted from Params.
// Cause is dropped on purpose: it is the engineer-only tag and does not cross
// the wire (see the QueueCause type doc).
type DropoffCapacityPreview struct {
	Blocked      bool   `json:"blocked"`
	Reason       string `json:"reason,omitempty"`
	DeliveryNode string `json:"delivery_node"`
}

// PreviewDropoffCapacity answers CheckDropoffCapacity for a node with no order
// to exclude, so every inbound order counts. The UI asks it before submitting,
// to render "this would queue" inline, as the Edge's
// Engine.PreviewChangeoverPlan previews a changeover. It is a best-effort
// snapshot, not a reservation: the gates that enforce capacity run at dispatch
// (PlanningService.decideTransport, the fulfillment scanner's fulfill, the
// loader placements).
func (d *Dispatcher) PreviewDropoffCapacity(deliveryNode string) DropoffCapacityPreview {
	blocked, block := CheckDropoffCapacity(d.db, deliveryNode, 0)
	reason := ""
	if blocked {
		reason = waitSentence(protocol.QueueWaitingForSlot, block.Cause, block.Params)
	}
	return DropoffCapacityPreview{
		Blocked:      blocked,
		Reason:       reason,
		DeliveryNode: deliveryNode,
	}
}
