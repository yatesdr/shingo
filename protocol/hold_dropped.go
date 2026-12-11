package protocol

import "time"

// SubjectHoldDropped is the Edge's message to Core, a subject on shingo.orders,
// that one produce seat's hold (pending_uop_delta / pending_uop_payload) was
// dropped, in part or whole, without replaying onto a bin. Core writes one
// hold_dropped row (no bin) per message and lists it on /inventory beside the
// declared-full stamps, among them the next bin's, which the drop made short.
//
// An older Core drops it on the SubjectRouter's unknown-subject path without
// holding back what follows, so what it was sent is lost: deploy Core first.
// PIN: TestUnknownSubjectIsDroppedAndTheNextIsHandled (protocol/router)
// It neither expires nor dead-letters, and a redelivery writes nothing (its
// MustArriveTable row).
const SubjectHoldDropped = "inventory.hold_dropped"

// Why a produce seat's hold was dropped. The Edge names one of these on each
// hold_dropped row (shingo-edge/engine/produce_hold.go says when each is
// written); Core stores it verbatim in the row's detail and the /inventory
// list prints it. Stable strings: historical rows carry them.
const (
	// HoldDropNoCarrier: a seat's standing hold that no coming carrier will
	// take: found at a tick on an unbound seat with no live order placing a
	// carrier at the node, at the bind of a carrier no order of this Edge's
	// brought (a stranger's landing, a hand load), or at a person's count
	// (CalledBy says which).
	HoldDropNoCarrier = "no_carrier"
	// HoldDropBackstop: a hold larger than the pack found at replay onto a
	// bound bin; the tick's own input is charged and the hold is dropped.
	HoldDropBackstop = "backstop"
	// HoldDropHoldCap: a produce seat's pile that a stroke would take past one
	// pack (the Edge's NodeClaim.HoldCap), bound or not, carrier coming or not;
	// the pile is dropped whole, Qty the pile before the stroke, and the seat
	// sets nothing aside until another cart binds there or a person enters a
	// count. An older Edge sent the excess over one pack, from a bound seat at
	// its pack.
	HoldDropHoldCap = "hold_cap"
	// HoldDropCutover: the process's active style flipped to a part the hold
	// is not of; the departing part's hold is cleared at the flip.
	HoldDropCutover = "cutover"
	// HoldDropForeignHold: the strokes a bound bin had no room for, at a seat
	// holding another part: they are dropped rather than held under that
	// part's label, and the other part's hold stays for its own bin.
	HoldDropForeignHold = "foreign_hold"
	// HoldDropSweep: the periodic or boot sweep found an unbound seat's hold
	// with no live order placing a carrier at the node.
	HoldDropSweep = "sweep"
	// HoldDropFlipCarryOverflow: a sequential flip carried the departing
	// seat's hold to its partner and part of it fit nowhere.
	HoldDropFlipCarryOverflow = "flip_carry_overflow"
	// HoldDropNoBin: strokes no cart takes, counted while nothing was set to
	// take them (a fork-truck-fed seat between bins, a seat stopped past one
	// pack). They were not held, so this is no hold on the seat: a no-cart
	// stretch goes as one row per run of one part when it ends, Qty that run's
	// strokes of PayloadCode.
	HoldDropNoBin = "no_bin"
)

// HoldDropped is one dropped produce hold, sent on SubjectHoldDropped. The
// station is the envelope's source; the body does not repeat it.
type HoldDropped struct {
	// Node is the Core node name of the produce seat whose hold was dropped.
	Node string `json:"node"`
	// PayloadCode is the part the hold was of, "" when the hold carried none.
	PayloadCode string `json:"payload_code"`
	// Qty is the units dropped, in cycles (the hold's unit). A negative Qty is
	// a negative hold of another part, which a seat whose claim changed role
	// can carry.
	Qty int64 `json:"qty"`
	// Reason is one of the HoldDrop* constants.
	Reason string `json:"reason"`
	// CalledBy names the Edge path that dropped it ("edge:tick",
	// "edge:recount", "edge:manual-load", ...), a person's act among them.
	CalledBy string `json:"called_by,omitempty"`
	// OccurredAt is when the Edge dropped it, on the Edge's clock.
	OccurredAt time.Time `json:"occurred_at"`
	// OrderID is the Edge UUID of the order a sequential flip's drop names
	// (the order whose release made the flip), "" on any other drop.
	OrderID string `json:"order_id,omitempty"`
}
