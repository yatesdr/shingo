package rds

import "shingo/protocol"

// Response is the common RDS API response envelope.
type Response struct {
	Code     int    `json:"code"`
	Msg      string `json:"msg"`
	CreateOn string `json:"create_on"`
}

// OrderState represents RDS order lifecycle states.
type OrderState string

const (
	StateCreated        OrderState = "CREATED"
	StateToBeDispatched OrderState = "TOBEDISPATCHED"
	StateRunning        OrderState = "RUNNING"
	StateFinished       OrderState = "FINISHED"
	StateFailed         OrderState = "FAILED"
	StateStopped        OrderState = "STOPPED"
	StateWaiting        OrderState = "WAITING"
)

// IsTerminal reports whether the vendor is done with the order in the sense
// Core's dispatch state machine keys on: FINISHED and STOPPED. FAILED is not
// terminal here: it maps to Core's faulted, a grace state with a recovery
// timer. Callers asking "does the fleet still have work on this" add FAILED
// themselves (dispatch's isTerminalVendorState, the simulator's
// isEvictableTerminal).
func (s OrderState) IsTerminal() bool {
	return s == StateFinished || s == StateStopped
}

// CoreStatus maps a vendor state to Core's status, the map the SEER adapter
// and the simulator both read. Each keeps its own answer for a state it does
// not recognise, which is why this reports ok=false instead of choosing one.
func (s OrderState) CoreStatus() (protocol.Status, bool) {
	switch s {
	case StateCreated, StateToBeDispatched:
		return protocol.StatusDispatched, true
	case StateRunning:
		return protocol.StatusInTransit, true
	case StateWaiting:
		return protocol.StatusStaged, true
	case StateFinished:
		return protocol.StatusDelivered, true
	case StateFailed:
		return protocol.StatusFaulted, true
	case StateStopped:
		return protocol.StatusCancelled, true
	}
	return "", false
}
