package domain

// dig_asker.go — the order a dig-lock question is asked on behalf of.
//
// IT LIVES HERE, NOT IN store/reservations. The planner and its parts
// (binresolver, binsource, the source finder) carry the asker through every question and must
// not import store/reservations, which holds the writers (the planner-purity
// depguard rule). The type and its Go answers live here; reservations keeps
// aliases for every caller, and DigExclusionSQL, the SQL twin of ExcludedBy,
// stays in store/reservations/dig_exclusion.go beside the rows it reads.

// DigAsker is the order a dig-lock question is being asked ON BEHALF OF.
//
// Two ids because a dig lock is held by ONE order but legitimately serves TWO:
// a compound child works inside a lane its compound parent locked, and in
// expose mode the parent inherits a lock its children took. laneOwnerFor is
// the dispatch-side resolution of that pair; this type is what it resolves to.
type DigAsker struct {
	// OrderID is the order that wants the lane.
	OrderID int64
	// LaneOwner is the order that would hold a lane lock on OrderID's behalf:
	// its compound parent, or OrderID itself when it has none.
	LaneOwner int64
}

// Anyone is the asker for a question with no particular order behind it.
// Every dig excludes it (an order id is not zero, so both comparisons in
// ExcludedBy fail open to "excluded"), so a call site with no order in hand
// gets the owner-blind answer.
var Anyone = DigAsker{}

// AskerFor builds the asker for an order and the order that owns lane locks on
// its behalf. Pass laneOwner == orderID when the order has no compound parent.
func AskerFor(orderID, laneOwner int64) DigAsker {
	if laneOwner == 0 {
		laneOwner = orderID
	}
	return DigAsker{OrderID: orderID, LaneOwner: laneOwner}
}

// Owns reports whether orderID is this asker — itself, or the order that holds
// lane locks on its behalf. It is the positive spelling, and the comparison
// lives here: ExcludedBy is written in terms of it, so the pair cannot drift.
// ExcludedBy asks it of a dig row about an order that wants the lane ("does
// this excavation keep me out"); Owns asks it of an ordinary row about the
// dig being raised ("is this hold one of the rescue's own"). orderID 0 owns
// nothing: Anyone must match no row, or an owner-blind call site would exempt
// rows whose owner failed to read.
func (a DigAsker) Owns(orderID int64) bool {
	if orderID == 0 {
		return false
	}
	return orderID == a.OrderID || orderID == a.LaneOwner
}

// ExcludedBy reports whether a dig held by digOwner shuts this asker out.
//
// digOwner == 0 means no dig holds the lane, which excludes nobody. Note the
// direction: this answers "keep out", so the OWNER arms return false. Callers
// that want "may I" invert it.
func (a DigAsker) ExcludedBy(digOwner int64) bool {
	if digOwner == 0 {
		return false
	}
	return !a.Owns(digOwner)
}

// Args returns the two bind values reservations.DigExclusionSQL's placeholders take, in the
// order the placeholders were named. Kept beside the renderer so a caller
// cannot pass them in the wrong order or forget one.
func (a DigAsker) Args() []any { return []any{a.OrderID, a.LaneOwner} }
