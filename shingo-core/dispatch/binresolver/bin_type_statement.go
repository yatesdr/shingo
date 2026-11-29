package binresolver

import (
	"fmt"

	"shingo/protocol"
	"shingocore/store/bins"
)

// Carrier is what a store resolution is putting down.
//
// ── WHY THIS IS A TYPE AND NOT A *int64 ─────────────────────────────────────
//
// It was `binTypeID *int64`, and nil meant two different things: "this may go
// anywhere" and "I could not work out what this is". The per-node Allowed Bin
// Types fence reads nil as the first, and the intake resolver passed nil meaning
// the second — so a knockdown resolved into a tote-only position at Hopkinsville
// on 2026-09-22 with every gate behaving exactly as written.
//
// That is not a bug in the fence. It is one value carrying two facts, which is
// the same shape that left payloadAllowedAt spelled into two of four branches
// and needed ngrpAtLevel copied into the capacity gate to stop the two
// disagreeing. A caller cannot omit this any more: it says what it is placing,
// or it says why it does not know, and "I forgot" is not spellable.
//
// ── UNKNOWN IS LOUD, NOT SILENT ─────────────────────────────────────────────
//
// An unknown bin type still resolves UNTYPED — refusing would turn a read fault
// into a parked robot, and untyped is what every order did before the fence
// existed. What changes is that the resolver SAYS SO, naming the reason its
// caller gave. There are eight resolution sites and reasoning about which of
// them can name a bin type is how this was got wrong twice; a line in the plant's
// own log answers it from real traffic in a shift.
type BinTypeStatement struct {
	typeID *int64
	// why is the caller's account of the gap, non-empty exactly when typeID is
	// nil and this is not NoBinType. It is written into the log line, so it has
	// to name the SITE and the reason — "intake: order not yet persisted", not
	// "unknown".
	why string
	// placing distinguishes a store (something is being put down, so the fence
	// applies) from a retrieve (nothing is, so it does not). Without it a
	// retrieve's NoBinType would log a gap on every call.
	placing bool
	// state is what stands on the cart being placed, when a site holds the cart
	// (KnownCarrier); blank when it names a type and no cart (KnownBinType).
	// The caps read it: a cart at 0 (tops & bottoms) is judged against its own
	// line, never the stack level (kanban.AtLevel).
	state protocol.CarrierState
	// part is the part the cart being placed carries ("" an empty), and
	// partKnown whether a caller said (ForPart); emptyOf is the part an empty
	// belongs to (ForEmptyOf). Only the group pick reads them, against a
	// member's part pin (storePart).
	part      string
	partKnown bool
	emptyOf   string
}

// KnownBinType names the bin type being placed, and no cart: a keeper ask, a
// step whose carrier is known by its type alone. The caps judge it on the
// stack line.
func KnownBinType(binTypeID int64) BinTypeStatement {
	return BinTypeStatement{typeID: &binTypeID, placing: true}
}

// KnownCarrier names the cart being placed: its type and what stands on it.
// Every site that holds the bin states it this way.
func KnownCarrier(b *bins.Bin) BinTypeStatement {
	return KnownTypeInState(b.BinTypeID, b.CarrierState()).ForPart(b.PayloadCode)
}

// KnownTypeInState names the type and the cart's state, for a site that read
// the two without the bin (store.DB.BinTypeForOrder).
func KnownTypeInState(binTypeID int64, state protocol.CarrierState) BinTypeStatement {
	return BinTypeStatement{typeID: &binTypeID, placing: true, state: state}
}

// BinTypeFrom lifts an already-optional id, for the callers that hold one and
// have their own account of the nil case.
func BinTypeFrom(binTypeID *int64, why string) BinTypeStatement {
	if binTypeID != nil {
		return KnownBinType(*binTypeID)
	}
	return UnknownBinType(why)
}

// UnknownBinType records that a store is being resolved without knowing what it
// places, and why. The reason is operator- and engineer-facing; name the site.
func UnknownBinType(why string) BinTypeStatement {
	if why == "" {
		why = "no reason given — a caller passed an unexplained unknown bin type"
	}
	return BinTypeStatement{why: why, placing: true}
}

// ForPart is the statement naming the part the cart being placed belongs to:
// its own payload when it carries one. A site that holds the cart says so
// (KnownCarrier); a plan step names the cart standing where its last lift was
// (plan's cartBeforeStepOver), the carrier the type fence reads. The order's
// payload is not the cart's: a part change's old cart rides an order for the
// new part.
func (c BinTypeStatement) ForPart(part string) BinTypeStatement {
	c.part, c.partKnown = part, true
	return c
}

// ForEmptyOf is the statement naming the part an EMPTY being placed belongs
// to: its order's part (the owner's ruling Q2, 2026-11-29: "an empty is just an
// empty"), whose home is the empty's own. Read only when the cart is empty.
func (c BinTypeStatement) ForEmptyOf(part string) BinTypeStatement {
	c.emptyOf = part
	return c
}

// Part is the part ForPart named ("" an empty), and whether one was named.
func (c BinTypeStatement) Part() (string, bool) { return c.part, c.partKnown }

// cartPart is a store's cart as the group pick reads it against a member's
// part pin: the part it carries ("" an empty), and for an empty the part it
// belongs to ("" when nobody said).
type cartPart struct {
	part, emptyOf string
}

// storePart is the cart of a store: the cart's own part when the statement
// names it, else the store's payload, which is the order's for a full.
func storePart(stated BinTypeStatement, payloadCode string) cartPart {
	c := cartPart{part: payloadCode, emptyOf: stated.emptyOf}
	if stated.partKnown {
		c.part = stated.part
	}
	return c
}

// NoBinType is a resolution that places nothing: a retrieve. It is not an
// unknown, and it never reports a gap.
var NoBinType = BinTypeStatement{}

// TypeID is the bin type, or nil when it could not be named. nil narrows
// nothing — see binTypeAllowed.
func (c BinTypeStatement) TypeID() *int64 { return c.typeID }

// State is what stands on the cart being placed; blank when no cart is held.
func (c BinTypeStatement) State() protocol.CarrierState { return c.state }

// gap reports whether this resolution is placing something it cannot name,
// which is the condition worth a log line.
func (c BinTypeStatement) gap() bool { return c.placing && c.typeID == nil }

func (c BinTypeStatement) String() string {
	if c.typeID != nil {
		return fmt.Sprintf("bin type %d", *c.typeID)
	}
	if !c.placing {
		return "nothing (retrieve)"
	}
	return "UNKNOWN (" + c.why + ")"
}
