package domain

import (
	"time"

	"shingo/protocol"
)

// OrderHistory is one row in the order_history table — a status-change
// audit trail for a single Order. Every transition through the
// lifecycle (pending → queued → dispatched → …) appends a row here so
// callers can render a timeline. It lives in domain so handlers and
// services can return order-with-history shapes without importing
// shingo-core/store/orders, which aliases it as orders.History.
type OrderHistory struct {
	ID      int64           `json:"id"`
	OrderID int64           `json:"order_id"`
	Status  protocol.Status `json:"status"`
	Detail  string          `json:"detail"`

	// Code / Actor / Ref are the typed reason. Empty on every uncoded
	// transition and on rows older than the columns: uncoded is the honest
	// value, not a gap to be filled in by substring-matching Detail.
	//
	// Code is a protocol.TermCode on a terminal row and a protocol.QueueCode
	// on a queued one. Ref says what the reason concerns, which is often the
	// actionable part when the code alone is coarse.
	Code  string            `json:"code,omitempty"`
	Actor string            `json:"actor,omitempty"`
	Ref   *protocol.TermRef `json:"ref,omitempty"`

	CreatedAt time.Time `json:"created_at"`
}
