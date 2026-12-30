// carrier.go — the vocabulary for "what is standing on this node" as distinct
// from "what was asked for". The Edge holds two facts that both spell
// themselves as a payload code: the requested identity (the active or target
// style's claim for the node) and the lineside identity (the carrier
// physically there, a fact only Core holds). Reading the first where the
// second is meant gives the incoming style's answer about the outgoing
// style's bin. Only the lineside identity is a named type, on new surfaces:
// other call sites convert at the boundary, where somebody decides which
// question they answer.
// PIN: TestBinAtNode_StampsTheBinsPayloadNotTheClaims.

package domain

// LinesidePayloadCode is the payload of the carrier PHYSICALLY on a node.
// Only Core can answer it: this side stores active_bin_id, an opaque Core id,
// and has no bins table.
//
// The requested identity has no counterpart type on purpose. It is a plain
// string everywhere already — on claims, on the wire, in the payload catalog —
// and naming it would mean converting at hundreds of sites for a distinction
// only one side of needs enforcing. Naming the lineside one is enough: it is
// the field a requested value must not be assigned to.
type LinesidePayloadCode string

func (p LinesidePayloadCode) String() string { return string(p) }

// LinesideCarrier is what is standing on a node, and whether that could be
// established at all. A known carrier with an empty payload is an empty
// carrier, an answer to act on; an unknown carrier is "nobody could tell",
// and a caller should not act on it (Core's carrierPayloadFor and the
// node-bins tri-state draw the same line). The zero value is the unknown
// carrier, so one nobody filled in is not an answer. An unknown carrier may
// carry an assumed part (AssumedCarrier), the part the position's active
// claim names, recorded at the bind; Payload refuses it as any unknown, the
// doorway records it (Recorded), and the seat's readers take it as the
// cart's part (RuntimeState.PartRecorded).
type LinesideCarrier struct {
	payload LinesidePayloadCode
	known   bool
}

// KnownCarrier records that the node's carrier was established. Pass "" for an
// empty carrier — that is an answer, not an absence.
func KnownCarrier(payload LinesidePayloadCode) LinesideCarrier {
	return LinesideCarrier{payload: payload, known: true}
}

// UnknownCarrier records that the question could not be answered. Equal to the
// zero value, so a struct nobody filled in reads as "cannot say".
func UnknownCarrier() LinesideCarrier { return LinesideCarrier{} }

// AssumedCarrier records a carrier no source could name as the part the
// position's active claim names (source CarrierAssumed): unknown, with the part
// a person is asked to confirm.
func AssumedCarrier(payload LinesidePayloadCode) LinesideCarrier {
	return LinesideCarrier{payload: payload}
}

// Recorded is what the doorway writes for the carrier: its part, known or
// assumed, and whether it is an answer.
func (c LinesideCarrier) Recorded() (LinesidePayloadCode, bool) { return c.payload, c.known }

// Payload returns the lineside payload and whether it is an answer at all.
// The bool is not a nil-check: false means unreadable, and "" with true means
// the carrier is empty.
func (c LinesideCarrier) Payload() (LinesidePayloadCode, bool) {
	if !c.known {
		return "", false
	}
	return c.payload, true
}

// Known reports whether the carrier could be established. For callers that
// only need to decide whether to act, not what to act on.
func (c LinesideCarrier) Known() bool { return c.known }

// IsEmpty reports a carrier that is known to be carrying nothing. False for an
// unknown carrier — "I cannot tell" is not "it is empty", and treating it as
// such is how an unreadable node gets material ordered onto it.
func (c LinesideCarrier) IsEmpty() bool { return c.known && c.payload == "" }

// CarrierSource names who is asserting what the carrier at a node is.
//
// Every write of the lineside identity goes through one doorway and names one
// of these: not to rank them (an automatic source is not more trustworthy
// than a person here), but so a later reader can tell which question was
// answered.
//
// This mirrors the demand vocabulary, where demand arrives by threshold or by
// hand and demand-by-hand is never swept or silently re-aimed.
type CarrierSource string

const (
	// CarrierFromDelivery: Core named the carrier on the delivery envelope,
	// read off the bin row itself. The ordinary case.
	CarrierFromDelivery CarrierSource = "delivery"

	// CarrierFromLanding: Core named the carrier on its landing
	// (transit.bin_landed), read off the bin row in the
	// transaction that put it at this node: the part, and whether Core knows
	// it. The ordinary case once a Core sends landings; delivery is the older
	// Core's.
	CarrierFromLanding CarrierSource = "landing"

	// CarrierFromOperator: a person put this carrier here and said what it is.
	// On a manual load no envelope arrives ahead of them, so their assertion
	// is first-class, not a fallback.
	CarrierFromOperator CarrierSource = "operator"

	// CarrierFromReconcile: Core named the carrier when the Edge re-read a node
	// against Core's bin row after an aborted order (the cancel reconcile), off
	// the same row it rebinds the count from.
	CarrierFromReconcile CarrierSource = "reconcile"

	// CarrierDeparted: the carrier left. Its identity leaves with it, or the
	// next occupant inherits it and it is read as a fact about them.
	CarrierDeparted CarrierSource = "departed"

	// CarrierAssumed: no source could name the carrier when it was bound (a
	// cart placed by hand, an older Core's bind, a seat from before the known
	// bit), so the doorway recorded the part the position's active claim
	// names. The known bit stays false: it is an assumption, which a
	// person confirms by naming the cart. The seat's readers take the recorded
	// part as the cart's (RuntimeState.PartRecorded), so a style flip does not
	// move it; any later source writes over it as over any other.
	CarrierAssumed CarrierSource = "assumed"

	// CarrierFromStroke: a production stroke put parts into a carrier the seat
	// recorded by name as another part, empty (RuntimeState.EmptyOfAnotherPart):
	// the carrier is the part the process filled it with, its claim's, as
	// Core's first produce stroke binds it. Written with the charge
	// (Engine.chargeNaming).
	CarrierFromStroke CarrierSource = "stroke"

	// CarrierNotSeen: no source has spoken; the column's default, what a seat
	// that never saw a carrier reads. Written over a departure that no longer
	// describes the seat: an unbound produce seat whose strokes passed a whole
	// pack after its carrier left has had a carrier placed some other way, so
	// the seat cannot say what stands on it (Engine.dropPileAndLogTick).
	CarrierNotSeen CarrierSource = ""
)

// Cycle counting is not a carrier source: a count does not assert identity.
// Core's bin-count answer carries the bin id, the counts and the epoch, and
// no payload; the operator counted parts, not what the carrier is, so a
// count routed here would invent an identity nobody gave. A production stroke
// differs: the process put its part into the carrier (CarrierFromStroke).
