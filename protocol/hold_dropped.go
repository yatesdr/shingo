package protocol

import "time"

// Why a produce seat's hold was dropped. The Edge names one of these on each
// hold_dropped row of its station log (shingo-edge/engine/produce_hold.go says
// when each is written), and the count rule on each drop it returns
// (StrokeOutcome.Drops). Stable strings: historical rows carry them, the Edge's
// and Core's own from before the station log.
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
	// HoldDropHoldCap: a produce seat's pile that a stroke, or a sequential
	// flip's carry onto the seat, would take past one pack (the Edge's
	// NodeClaim.HoldCap), bound or not, carrier coming or not; the pile is
	// dropped whole and the seat sets nothing aside until another cart binds
	// there or a person enters a count. Qty is the pile less what the seat's
	// bin took of it at that stroke; from a flip, the seat's pile with the
	// carried parts its bin had no room for.
	// An older Edge sent the excess over one pack, from a bound seat at its
	// pack.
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
	// seat's hold to a partner holding another part's ticks; what the
	// partner's bin did not take is dropped, and that other hold stays. An
	// older Edge also sent the excess over one pack of a carry onto a hold of
	// the same part.
	HoldDropFlipCarryOverflow = "flip_carry_overflow"
	// HoldDropNoBin: strokes no cart takes, counted while nothing was set to
	// take them (a fork-truck-fed seat between bins, a seat stopped past one
	// pack, and a sequential flip's carry onto a stopped seat). The seat holds
	// none of them, so this is no hold on it: a no-cart stretch goes as one row
	// per run of one part when it ends, Qty that run's strokes of PayloadCode.
	HoldDropNoBin = "no_bin"
)

// HoldDropped is one dropped produce hold: a drop the count rule returns
// (StrokeOutcome.Drops) or the Edge makes. The Edge stamps a copy with Node,
// CalledBy and OccurredAt and writes it as a hold_dropped row of its station
// log (shingo-edge engine stampDrops, holdDropRow).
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
}
