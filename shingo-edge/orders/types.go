package orders

import (
	"shingo/protocol"
)

// The order types, aliased from protocol's typed constants so Edge and Core
// agree on the wire and a raw string does not pass for one.
const (
	TypeRetrieve = protocol.OrderTypeRetrieve
	TypeMove     = protocol.OrderTypeMove
	TypeComplex  = protocol.OrderTypeComplex
)

// The order statuses, aliased from protocol. The Edge mirrors Core's
// vocabulary: queued, dispatched and faulted land on the Edge's row when Core
// pushes them by order.update or a boot snapshot (LifecycleService's
// ApplyCoreStatus and ApplyCoreStatusSnapshot). This Edge writes
// StatusSourcing nowhere.
const (
	StatusPending      = protocol.StatusPending
	StatusSourcing     = protocol.StatusSourcing
	StatusQueued       = protocol.StatusQueued
	StatusSubmitted    = protocol.StatusSubmitted
	StatusDispatched   = protocol.StatusDispatched
	StatusAcknowledged = protocol.StatusAcknowledged
	StatusInTransit    = protocol.StatusInTransit
	StatusStaged       = protocol.StatusStaged
	StatusDelivered    = protocol.StatusDelivered
	StatusConfirmed    = protocol.StatusConfirmed
	StatusCancelled    = protocol.StatusCancelled
	StatusFailed       = protocol.StatusFailed
	StatusSkipped      = protocol.StatusSkipped
	StatusReshuffling  = protocol.StatusReshuffling
	StatusFaulted      = protocol.StatusFaulted
)

// The dispatch reply types Manager.HandleDispatchReply takes from the
// messaging layer's EdgeHandler.
const (
	ReplyAck       = "ack"
	ReplyWaybill   = "waybill"
	ReplyUpdate    = "update"
	ReplyDelivered = "delivered"
	ReplyError     = "error"
	ReplySkipped   = "skipped"
	ReplyStaged    = "staged"
	ReplyCancelled = "cancelled"
	ReplyQueued    = "queued"
)

// IsValidTransition delegates to the canonical state machine in protocol.
func IsValidTransition(from, to protocol.Status) bool {
	return protocol.IsValidTransition(from, to)
}

// IsTerminal delegates to the canonical definition in protocol.
func IsTerminal(status protocol.Status) bool {
	return protocol.IsTerminal(status)
}

// IsTerminalSuccess reports whether a terminal order ran its half (confirmed),
// as opposed to dying (failed, cancelled) or being found moot (skipped: its
// swap partner is Core's to decide, in dispatch's HandleSwapPeerTerminal).
// Delivered is not terminal. Nothing in the tree calls it.
func IsTerminalSuccess(status protocol.Status) bool {
	return status == StatusConfirmed
}

// WaitKindStation is protocol.WaitKindStation, the one definition, which
// Core's dispatch.WaitKindStation aliases too: the wait kind a station wait
// carries. The engine's waitKindStation derives from it.
const WaitKindStation = protocol.WaitKindStation
