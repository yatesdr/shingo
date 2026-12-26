package stationlog

import (
	"slices"

	"shingo/protocol"
)

// verdict.go: whose parts. whoseParts places one draw of a station's log against
// the placements Core holds at the draw's seat node, by stamp and log
// position, never by a clock: docs/uop-architecture.md, "Whose parts", is the
// table it implements, rows 0 to 8 in order. Pure: the page apply reads the
// facts and stores the verdict.
// PIN: TestWhoseParts_EachRowAndEachBoundary, TestWhoseParts_Properties

// Effect is what a draw's outcome did with a cart: charged the seat's cart,
// logged its parts with no cart, or neither (held, dropped, a wrong part, a
// pile drain, nothing).
type Effect int

// The effects. EffectNone is the zero value.
const (
	EffectNone Effect = iota
	EffectCart
	EffectNoCart
)

// effectOf is the effect of a rule outcome and the parts it moved: a charge
// or a strict charge with parts on the cart is EffectCart; a stroke logged
// against the position or joined to the no-cart stretch is EffectNoCart; a
// wrong part and everything else (held, thrown away with no stretch, a strict
// stroke that charged 0) is EffectNone.
func effectOf(out protocol.StrokeOutcome) (Effect, int) {
	switch {
	case out.Kind == protocol.StrokeWrongPart:
		return EffectNone, 0
	case (out.Kind == protocol.StrokeCharged || out.Kind == protocol.StrokeStrict) && out.Charge != 0:
		return EffectCart, out.Charge
	case out.Logged > 0:
		return EffectNoCart, out.Logged
	case out.Stretch > 0:
		return EffectNoCart, out.Stretch
	}
	return EffectNone, 0
}

// Side is what a placement did at the draw's node.
type Side string

// The sides. A reseat left and reached the node on one stamp.
const (
	Arrived  Side = "arrived"
	Left     Side = "left"
	Reseated Side = "reseated"
)

// NodePlacement is one placement that left or reached the draw's node: its
// stamp, the cart and the cart's part as Core holds it, its side, whether it
// is the upgrade's row, whether a robot landed the cart (Robot: its
// bin_placements.source is one of helpers.RobotLanded), and the draw's
// station's era and applied row as the move read them at this node (Recorded
// false where the row names no such station at the node).
type NodePlacement struct {
	Seq      int64
	Cart     int64
	Part     string
	Side     Side
	Upgrade  bool
	Robot    bool
	Recorded bool
	Era      int64
	Applied  int64
}

// arrives reports whether p put its cart at the node.
func (p NodePlacement) arrives() bool { return p.Side == Arrived || p.Side == Reseated }

// DrawFacts is what whoseParts reads of one draw: its key (Era, ID), the seat's
// told stamp on it (nil for none), whether it is a catch-up and, for one, the
// seat's told stamp before the stop it catches up (ToldBefore, nil where the
// Edge kept none), its effect, the seat's cart on it (open or closed; 0 for
// none), the parts a cart may carry to take it (its part and the claim's
// alternates), every placement at the seat's node, and the lowest stamp among
// the placements Core holds anywhere (0 for none).
type DrawFacts struct {
	Era         int64
	ID          int64
	Told        *int64
	CatchUp     bool
	ToldBefore  *int64
	Effect      Effect
	Cart        int64
	Parts       []string
	Placements  []NodePlacement
	LowestStamp int64
}

// toldMoved reports whether a cart word may have moved the seat's told stamp
// since the stop d catches up: its told stamp is not the one it had before
// the stop, or the Edge kept none before it (not known is not unmoved).
func (d DrawFacts) toldMoved() bool {
	return d.ToldBefore == nil || d.Told == nil || *d.ToldBefore != *d.Told
}

// Verdict is whoseParts's answer: the row that matched, and what it says.
// Stands: the draw counts as the Edge decided it. ChargeTo: the arriving cart
// the draw is charged to (row 5's; row 2's, the one arrival in a catch-up's
// stretch). Waits: row 7, settled by settleWait or by the wait's end
// (WaitEnded). Flagged: unplaced, for /inventory's doubt list. CorrectTo: row
// 4's cart for the seat (0 for none). Ends: row 7's end of the seat cart's stay.
// StaySeq: the stamp of the placement that began the stay of the cart the
// draw counts against (C's arrival, the arrival ChargeTo names; the told
// stamp at rows 0 and 1), which the fold reads to place the draw against a
// declaration made at no log row. A capture, which no row judges, keeps one
// only for a bin its seat did not hold (placedAt).
type Verdict struct {
	Row       int
	Stands    bool
	ChargeTo  int64
	Waits     bool
	Flagged   bool
	CorrectTo *int64
	Ends      *NodePlacement
	StaySeq   int64
	CatchUp   bool
}

// RowFirstSinceClose is the verdict row (m6_row) of a draw of a counter's
// first count since the station's era closed (markFirstSinceClose), outside
// the table's rows 0 to 8: flagged, with the parts the Edge charged kept on
// it, so it moves no cart. Its strokes were counted by the closed era's rows
// above the close, or made while the station's file was lost.
// PIN: TestRestore_TheFirstCountSinceACloseIsFlaggedAndCountsNothing
const RowFirstSinceClose = 9

// RowCatchUp is the table's row (m6_row) of a catch-up its seat's cart words
// or placements overtook: charged to the one cart that arrived in its stretch,
// else flagged (whoseParts); and of one standing on its seat's cart a person
// cleared in the stretch, counted past what that cart held, flagged
// (judgeOne). The doubt list names its bins (CatchUpBins), and the fold's
// Flagged leaves it out.
const RowCatchUp = 2

// whoseParts is the table's verdict on d: rows 0 to 8 in order, the first match
// ending it. Row 1: d's told stamp is above every placement Core holds at the
// node and above Core's lowest stamp, so Core's record there is older than
// what it told the seat (a restored Core lost the stamps its catch-up moved
// past, bins.CatchUpPlacementSeq). A placement is before d when its stamp is
// at or below d's told stamp or it is the upgrade's row, after d when d's id
// is at or below its applied row in d's era, and unordered otherwise; before
// wins. C is the cart at the node after the before-placements in stamp order;
// U the unordered ones, less a reseat of the seat's cart. Row 7's end of the
// seat cart's stay, while C is that cart, is a leave of it or another's arrival.
// PIN: TestRestore_ADrawToldAPlacementCoreLostStandsOnTheEdgesWord, TestRestore_ADrawToldAtOrBelowWhatCoreHoldsIsJudged
func whoseParts(d DrawFacts) Verdict {
	if d.Told == nil {
		return Verdict{Row: 0, Stands: true}
	}
	t := *d.Told
	if t > d.LowestStamp && t > highestAt(d.Placements) {
		return Verdict{Row: 1, Stands: true, StaySeq: t}
	}
	before, u := d.split(t)
	c, stay := cartAfter(before)
	charged := d.Effect == EffectCart
	if d.CatchUp && (charged || (d.Effect == EffectNoCart && anyArrival(u))) && (d.toldMoved() || len(u) > 0) {
		if a, ok := d.stretchArrival(); ok {
			return Verdict{Row: RowCatchUp, ChargeTo: a.Cart, StaySeq: a.Seq, CatchUp: true}
		}
		return Verdict{Row: RowCatchUp, Flagged: true, CatchUp: true}
	}
	if len(u) == 0 && d.Cart == c {
		return Verdict{Row: 3, Stands: true, StaySeq: stay}
	}
	if len(u) == 0 {
		to := c
		v := Verdict{Row: 4, CorrectTo: &to}
		if charged || d.Effect == EffectNoCart {
			v.Flagged = true
		} else {
			v.Stands = true
		}
		return v
	}
	if len(u) == 1 && d.takes(u[0]) && d.Cart == 0 && c == 0 && d.Effect == EffectNoCart {
		return Verdict{Row: 5, ChargeTo: u[0].Cart, StaySeq: u[0].Seq}
	}
	if !charged {
		return Verdict{Row: 6, Stands: true}
	}
	if len(u) == 1 && d.Cart != 0 && c == d.Cart && endsStayOf(u[0], d.Cart) {
		lift := u[0]
		return Verdict{Row: 7, Waits: true, Ends: &lift, StaySeq: stay}
	}
	return Verdict{Row: 8, Flagged: true}
}

// takes reports whether p is an arrival that may take d's parts: a cart that
// arrived (not a reseat) carrying one of them. Row 5 and row 2's charge read
// it alike; row 2 also asks that a robot landed it (stretchArrival).
func (d DrawFacts) takes(p NodePlacement) bool {
	return p.Side == Arrived && slices.Contains(d.Parts, p.Part)
}

// stretchArrival is the arrival a catch-up at row 2 is charged to: the one
// arrival in its stretch, when that arrival takes its parts (takes), a robot
// landed it (a bin made at the seat or set there by a person keeps its count)
// and its cart did not leave again in the stretch. The stretch
// is the placements stamped above the told stamp the seat had before the
// stop, among those before the draw at its told stamp, less the upgrade's
// row, and those unordered with it (split: U, less a reseat of the seat's
// cart). false where the Edge kept no told stamp before the stop: the stretch
// is not known.
// PIN: TestWhoseParts_EachRowAndEachBoundary (the row 2 cases), TestWhoseParts_Properties
func (d DrawFacts) stretchArrival() (NodePlacement, bool) {
	if d.ToldBefore == nil {
		return NodePlacement{}, false
	}
	before, u := d.split(*d.Told)
	var stretch []NodePlacement
	for _, p := range append(before, u...) {
		if p.Seq > *d.ToldBefore && !p.Upgrade {
			stretch = append(stretch, p)
		}
	}
	var one NodePlacement
	n := 0
	for _, p := range stretch {
		if p.arrives() {
			one, n = p, n+1
		}
	}
	if n != 1 || !d.takes(one) || !one.Robot {
		return NodePlacement{}, false
	}
	for _, p := range stretch {
		if p.Side == Left && p.Cart == one.Cart && p.Seq > one.Seq {
			return NodePlacement{}, false
		}
	}
	return one, true
}

// split divides d's placements into before (in stamp order) and unordered (U,
// in stamp order, less a reseat of the seat's cart), at told stamp t.
func (d DrawFacts) split(t int64) (before, u []NodePlacement) {
	ps := slices.Clone(d.Placements)
	slices.SortFunc(ps, func(a, b NodePlacement) int { return int(a.Seq - b.Seq) })
	for _, p := range ps {
		switch {
		case p.Upgrade || p.Seq <= t:
			before = append(before, p)
		case p.Recorded && p.Era == d.Era && d.ID <= p.Applied:
		case p.Side == Reseated && p.Cart == d.Cart:
		default:
			u = append(u, p)
		}
	}
	return before, u
}

// highestAt is the highest stamp among ps; 0 for none.
func highestAt(ps []NodePlacement) int64 {
	var h int64
	for _, p := range ps {
		h = max(h, p.Seq)
	}
	return h
}

// cartAfter is the cart at the node after ps (in stamp order) and the stamp of
// the placement that put it there; 0 and 0 for none. An arrival puts its cart
// there whatever stood there (it ends that cart's stay); a leave takes its
// cart off when that cart is the one there.
func cartAfter(ps []NodePlacement) (cart, stay int64) {
	for _, p := range ps {
		switch {
		case p.arrives():
			cart, stay = p.Cart, p.Seq
		case p.Cart == cart:
			cart, stay = 0, 0
		}
	}
	return cart, stay
}

// anyArrival reports whether any of u put a cart at the node.
func anyArrival(u []NodePlacement) bool {
	return slices.ContainsFunc(u, NodePlacement.arrives)
}

// endsStayOf reports whether p ends the stay of cart at the node: a leave of
// it, or another cart's arrival.
func endsStayOf(p NodePlacement, cart int64) bool {
	if p.Side == Left {
		return p.Cart == cart
	}
	return p.Cart != cart
}

// Tail is one row of a station's log after a waiting draw's lift, as
// settleWait reads it: its id, its kind, and for a told row its node and
// stamp, for a seat deleted its seat.
type Tail struct {
	ID    int64
	Kind  string
	Node  string
	Stamp int64
	Seat  int64
}

// The row kinds settleWait reads (the Edge's log kinds).
const (
	KindTold         = "told"
	KindSeatDeleted  = "seat_deleted"
	KindCoreNotHeard = "core_not_heard"
)

// settleWait is row 7's wait for draw id at seat (node) against tail, the
// station's log rows above the lift's applied row in id order. It waits for
// the seat's next cart row, the first told row at node above id: the wait
// stands when that row carries the lift's stamp, whatever its word (a pickup,
// a retire, the seat repair's heal), and no start row and no "Core not heard"
// row lies in tail before it, and is flagged otherwise. A seat-deleted row for the seat before it ends the wait
// flagged. settled false: neither is in tail yet.
func settleWait(lift NodePlacement, id, seat int64, node string, tail []Tail) (settled, stands bool) {
	crossed := false
	for _, r := range tail {
		switch {
		case r.Kind == protocol.LogKindStart || r.Kind == KindCoreNotHeard:
			crossed = true
		case r.ID <= id:
		case r.Kind == KindSeatDeleted && r.Seat == seat:
			return true, false
		case r.Kind == KindTold && r.Node == node:
			return true, r.Stamp == lift.Seq && !crossed
		}
	}
	return false, false
}

// WaitAcks is how many heartbeat acks a row-7 wait outlasts before it ends
// unplaced and flagged, "no cart word followed".
const WaitAcks = 3
