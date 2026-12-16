package protocol

// count_rule.go is the counting rule, one copy for both servers: what one
// stroke does at one seat (Stroke) and what a RELEASE says of a cart's count
// (Release). Every setting and every fact of the seat is a value passed in and
// decided here; nothing here reads a clock, a table or a message, so a draw that
// records its StrokeInput and CountRuleVersion can be decided again anywhere.
// What runs before the rule is the Edge's: the A/B split, the produce shares,
// the lineside pile and the PLC part's attribution (shingo-edge's walkTick).
// PIN: TestStroke_ConsumeChargesAnOpenCartOfItsPartAtAnyCount, TestRelease_DeclaresFullOnlyInsideTheTolerance, TestStroke_WrongPartChargesNoCart

// CountRuleVersion is the version of the rule Stroke and Release decide by.
// It should move whenever the outcome for some input moves.
const CountRuleVersion = 2

// CountSettings are a seat's counting settings, its claim's values as stored:
// the role, the pack (the UOP capacity; 0 for none), strict_pack, the hold
// limit and pack_tolerance_pct. Which of them apply is decided here
// (StrictPack, HoldCap, Tolerance), not by the reader.
type CountSettings struct {
	Role         ClaimRole `json:"role"`
	Pack         int       `json:"pack"`
	Strict       bool      `json:"strict"`
	HoldLimit    int       `json:"hold_limit"`
	TolerancePct int       `json:"tolerance_pct"`
}

// StrictPack is the pack the strict arm caps a bound cart at: the pack, for a
// produce seat with strict_pack set and a pack; 0 when the arm does not apply.
func (s CountSettings) StrictPack() int {
	if !s.Strict || s.Role != ClaimRoleProduce || s.Pack <= 0 {
		return 0
	}
	return s.Pack
}

// HoldCap is the most a produce seat sets aside: one pack (0 with none), or
// the hold limit where the strict arm applies and the limit is below the pack.
// Every "past one pack" decision reads it: a stroke's here, a sequential
// flip's carry and a lift's re-hold on the Edge.
func (s CountSettings) HoldCap() int {
	if s.StrictPack() > 0 && s.HoldLimit > 0 && s.HoldLimit < s.Pack {
		return s.HoldLimit
	}
	return s.Pack
}

// Tolerance is the strict pack's miscount tolerance in parts: the percent of
// the pack rounded down, so it forgives no more than the percent typed, and at
// least 1, so a percent on a small pack is not silently none (5% of 10 is 1,
// of 132 is 6). 0 with no percent or no strict pack.
func (s CountSettings) Tolerance() int {
	pack := s.StrictPack()
	if pack == 0 || s.TolerancePct <= 0 {
		return 0
	}
	return max(1, pack*s.TolerancePct/100)
}

// ReleaseKind is what a RELEASE says of the departing cart's count.
type ReleaseKind string

const (
	// ReleaseAsCounted: the count ships as it stands: no strict pack, a count
	// at or past the pack, or no count (0 or below).
	ReleaseAsCounted ReleaseKind = "as_counted"
	// ReleaseShort: a strict cart short of its pack by more than the
	// tolerance; it ships its count, and the tile reads RELEASE SHORT.
	ReleaseShort ReleaseKind = "short"
	// ReleaseDeclaredFull: a strict cart short of its pack by no more than
	// the tolerance; the RELEASE declares it full at the pack.
	ReleaseDeclaredFull ReleaseKind = "declared_full"
)

// ReleaseOutcome is Release's answer: the kind, and the strict pack the count
// was read against (0: none).
type ReleaseOutcome struct {
	Kind ReleaseKind `json:"kind"`
	Pack int         `json:"pack"`
}

// Release is what a RELEASE of a cart counted at count says, under the seat's
// settings: as counted, short, or declared full at the strict pack.
func Release(s CountSettings, count int) ReleaseOutcome {
	pack := s.StrictPack()
	out := ReleaseOutcome{Kind: ReleaseAsCounted, Pack: pack}
	switch {
	case pack == 0 || count <= 0 || count >= pack:
	case pack-count <= s.Tolerance():
		out.Kind = ReleaseDeclaredFull
	default:
		out.Kind = ReleaseShort
	}
	return out
}

// DeclaredAt is the pack the RELEASE declares the cart full at, 0 for none.
// A station's RELEASE declares it inside the tolerance (ReleaseDeclaredFull);
// a person's RELEASE FULL (releaseFull) declares any strict cart short of its
// pack full, however short. A count at or past the pack is not declared.
func (o ReleaseOutcome) DeclaredAt(releaseFull bool) int {
	if o.Kind == ReleaseDeclaredFull || (releaseFull && o.Kind == ReleaseShort) {
		return o.Pack
	}
	return 0
}

// PLCPart is what the PLC's part read says of a stroke, as the Edge's
// attribution placed it: whether the part is known (a fresh read) and, when it
// is, whose part it is.
type PLCPart string

const (
	// PLCPartPlanned is the zero value: the part is not known (no fresh read),
	// or it is a part the plan makes (the running style's, the changeover
	// target's, the part running out). The stroke is the plan's.
	PLCPartPlanned PLCPart = ""
	// PLCPartOther: a fresh read of one other style's part, an off-plan
	// stroke at a seat whose part differs under the running style. No cart
	// takes it, with or without one at the seat: which cart the PLC draws
	// while another style's part runs would be a guess.
	PLCPartOther PLCPart = "other"
	// PLCPartUnplaced: a fresh read of a part no one style makes. No cart
	// takes it.
	PLCPartUnplaced PLCPart = "unplaced"
	// PLCPartItsCart: a stroke whose part at the seat is not in doubt: a
	// person's Charge of a ledger row, under the one style that runs its part,
	// or an off-plan stroke at a seat whose part is the same under the running
	// style. Only a cart of the stroke's part takes it.
	PLCPartItsCart PLCPart = "its-cart"
)

// StrokeInput is one stroke's share at one seat, as Stroke reads it: the
// seat's settings, the stroke, and the seat as the stroke found it. Parts is
// the share after the Edge's split: a produce share, or a consume draw in
// pieces after the lineside pile; a wrong part's share is counted in strokes.
type StrokeInput struct {
	CountSettings
	// Part is the stroke's part, the seat's claim's; AllowedParts are the
	// claim's other parts a cart may be and still take the stroke.
	Part         string   `json:"part"`
	AllowedParts []string `json:"allowed_parts,omitempty"`
	Parts        int      `json:"parts"`
	PLCPart      PLCPart  `json:"plc_part,omitempty"`
	// CartPresent: a cart is bound to the seat. CartClosed: the bound cart was
	// released empty, so its strokes are not its; a consume stroke reads it.
	CartPresent bool `json:"cart_present"`
	CartClosed  bool `json:"cart_closed"`
	// CartPart is the bound cart's part as the seat records it. With
	// CartPartRecorded false the seat records none: a consume stroke takes the
	// cart as its part, and CartPart is the running style's part at the seat,
	// the part a PLCPartItsCart stroke compares.
	CartPart         string `json:"cart_part"`
	CartPartRecorded bool   `json:"cart_part_recorded"`
	// Count is the bound cart's count; Held and HeldPart the seat's hold, the
	// parts set aside for the next cart of that part ("" goes to any part).
	Count    int    `json:"count"`
	Held     int    `json:"held"`
	HeldPart string `json:"held_part"`
	// Stopped: the seat threw away a pile past its cap and sets nothing aside.
	// Departed: no cart is bound and the last one departed (its pickup word
	// was heard). CartComing: a live order is placing a cart at the seat's
	// node; it is read only where NeedsCartComing says.
	Stopped    bool `json:"stopped"`
	Departed   bool `json:"departed"`
	CartComing bool `json:"cart_coming"`
}

// StrokeKind is the arm of the rule a stroke took.
type StrokeKind string

const (
	// StrokeNothing: no parts to place.
	StrokeNothing StrokeKind = "nothing"
	// StrokeCharged: the cart takes Charge; a consume cart is drawn down past
	// zero if need be, a produce cart is filled past its pack. With Replay the
	// seat's hold of the part rides onto the cart in Charge.
	StrokeCharged StrokeKind = "charged"
	// StrokeStrict: strict at the pack: the bound cart takes Charge, what fits
	// under its pack decided on its Count; the seat's hold becomes Hold.
	StrokeStrict StrokeKind = "strict"
	// StrokeHeld: set aside for the next cart: the hold becomes Hold of
	// HoldPart, the stroke's parts added.
	StrokeHeld StrokeKind = "held"
	// StrokeThrownAway: drop past the cap and stop: the pile ThrownAway goes,
	// the seat stops, and the stroke's rest joins the no-cart stretch.
	StrokeThrownAway StrokeKind = "thrown_away"
	// StrokeStopped: the unbound seat is stopped; the stroke joins the stretch.
	StrokeStopped StrokeKind = "stopped"
	// StrokeNotHeld: an unbound produce seat with no cart coming and not
	// between carts: the stroke joins the stretch and a standing pile drops.
	StrokeNotHeld StrokeKind = "not_held"
	// StrokeBesideOtherHold: a cart is coming and the seat holds another
	// part's pile: the stroke is placed nowhere and the stretch ends.
	StrokeBesideOtherHold StrokeKind = "beside_other_hold"
	// StrokeNoCart: a consume stroke with no open cart of its part: Logged
	// against the position.
	StrokeNoCart StrokeKind = "no_cart"
	// StrokeWrongPart: the PLC's part is no one style's, or another style's
	// at a seat whose part differs, or a PLCPartItsCart stroke finds no cart
	// of its part: Ledger goes to the ledger and no cart is charged.
	StrokeWrongPart StrokeKind = "wrong_part"
)

// StrokeOutcome is what one stroke does at one seat. Hold and HoldPart are the
// seat's hold after the stroke, on every arm. Drops are the hold_dropped rows
// the stroke writes, in order, beside a hold_cap row of ThrownAway when that is
// not 0. ForgetDeparture: the seat forgets its last cart's departure, so the
// next cart starts it afresh. OnCount: Charge was decided on Count, and a write
// should name that count. EndsStretch: the seat's no-cart stretch ends here.
type StrokeOutcome struct {
	Kind            StrokeKind    `json:"kind"`
	Charge          int           `json:"charge,omitempty"`
	Replay          bool          `json:"replay,omitempty"`
	OnCount         bool          `json:"on_count,omitempty"`
	Hold            int           `json:"hold"`
	HoldPart        string        `json:"hold_part,omitempty"`
	ThrownAway      int           `json:"thrown_away,omitempty"`
	ThrownAwayPart  string        `json:"thrown_away_part,omitempty"`
	Drops           []HoldDropped `json:"drops,omitempty"`
	Stop            bool          `json:"stop,omitempty"`
	ForgetDeparture bool          `json:"forget_departure,omitempty"`
	Stretch         int           `json:"stretch,omitempty"`
	EndsStretch     bool          `json:"ends_stretch,omitempty"`
	Logged          int           `json:"logged,omitempty"`
	Ledger          int           `json:"ledger,omitempty"`
}

// Stroke is what one stroke does at one seat. Pure.
func Stroke(in StrokeInput) StrokeOutcome {
	out, _ := in.decide()
	return out
}

// NeedsCartComing reports whether Stroke reads in.CartComing: an unbound
// produce seat, not stopped, with parts to place. Elsewhere the answer is not
// read, so a reader that must ask (a statement on the Edge) asks only here.
func (in StrokeInput) NeedsCartComing() bool {
	_, asked := in.decide()
	return asked
}

// HoldIsOf reports whether a hold recorded as heldPart may take, or replay
// onto, part. "" is a hold from before the part was recorded, which goes
// anywhere.
func HoldIsOf(heldPart, part string) bool {
	return heldPart == "" || heldPart == part
}

// BetweenCarts answers, for an unbound produce seat with no cart coming,
// whether parts more of part are held between carts: the seat's last cart
// departed, its hold is of the part, and the hold with them stays within capN.
// pastCap: everything but the size says hold, and they would take the hold
// past capN. A seat with no cap (capN 0) never holds here.
func BetweenCarts(capN int, departed bool, held int, heldPart, part string, parts int) (hold, pastCap bool) {
	if capN <= 0 || !departed || !HoldIsOf(heldPart, part) {
		return false, false
	}
	if held+parts > capN {
		return false, true
	}
	return true, false
}

// decide is Stroke, and whether it read CartComing.
func (in StrokeInput) decide() (StrokeOutcome, bool) {
	keep := StrokeOutcome{Hold: in.Held, HoldPart: in.HeldPart}
	switch in.PLCPart {
	case PLCPartUnplaced, PLCPartOther:
		keep.Kind, keep.Ledger = StrokeWrongPart, in.Parts
		return keep, false
	case PLCPartItsCart:
		if !in.CartPresent || in.CartPart == "" || !in.takes(in.CartPart) {
			keep.Kind, keep.Ledger = StrokeWrongPart, in.Parts
			return keep, false
		}
	}
	if in.Role == ClaimRoleConsume {
		return in.consume(keep), false
	}
	return in.produce(keep)
}

// takes reports whether a cart of part takes the stroke: the stroke's part or
// one of the claim's allowed parts.
func (in StrokeInput) takes(part string) bool {
	if part == in.Part {
		return true
	}
	for _, p := range in.AllowedParts {
		if p == part {
			return true
		}
	}
	return false
}

// consume is a consume seat's arm: an open cart of the stroke's part is drawn
// down by the parts, into the negative if need be; with none the parts are
// logged against the position.
func (in StrokeInput) consume(out StrokeOutcome) StrokeOutcome {
	switch {
	case in.Parts == 0:
		out.Kind = StrokeNothing
	case in.CartPresent && !in.CartClosed && (!in.CartPartRecorded || in.takes(in.CartPart)):
		out.Kind, out.Charge = StrokeCharged, in.Parts
	default:
		out.Kind, out.Logged = StrokeNoCart, in.Parts
	}
	return out
}

// produce is a produce seat's arm, and whether it read CartComing.
func (in StrokeInput) produce(out StrokeOutcome) (StrokeOutcome, bool) {
	held := in.Held
	switch {
	case in.CartPresent && in.StrictPack() > 0:
		return in.strict(out), false
	case in.CartPresent:
		out.Kind, out.Charge, out.EndsStretch = StrokeCharged, in.Parts, true
		if held != 0 && HoldIsOf(in.HeldPart, in.Part) {
			out.Charge, out.Replay, out.Hold, out.HoldPart = in.Parts+held, true, 0, ""
		}
		return out, false
	case in.Parts == 0:
		out.Kind = StrokeNothing
		return out, false
	case in.Stopped:
		out.Kind, out.Stretch = StrokeStopped, in.Parts
		return out, false
	}
	capN := in.HoldCap()
	if !in.CartComing {
		hold, pastCap := BetweenCarts(capN, in.Departed, held, in.HeldPart, in.Part, in.Parts)
		if pastCap {
			return in.throwAway(out, true), true
		}
		if !hold {
			return in.notHeld(out), true
		}
	}
	if held != 0 && !HoldIsOf(in.HeldPart, in.Part) {
		out.Kind, out.EndsStretch = StrokeBesideOtherHold, true
		return out, true
	}
	if capN > 0 && held+in.Parts > capN {
		return in.throwAway(out, false), true
	}
	out.Kind, out.Hold, out.HoldPart, out.EndsStretch = StrokeHeld, held+in.Parts, in.Part, true
	return out, true
}

// throwAway is the unbound seat's drop past the cap and stop: the whole pile
// goes and the whole stroke joins the stretch. Between carts the departure is
// forgotten with it.
func (in StrokeInput) throwAway(out StrokeOutcome, betweenCarts bool) StrokeOutcome {
	out.Kind, out.ThrownAway, out.ThrownAwayPart = StrokeThrownAway, in.Held, in.HeldPart
	out.Hold, out.HoldPart, out.Stop, out.ForgetDeparture, out.Stretch = 0, "", true, betweenCarts, in.Parts
	return out
}

// notHeld is the unbound seat with nothing coming and not between carts: the
// stroke joins the stretch, and a standing pile drops (no_carrier), whatever
// its part, since nothing is coming for any part. A negative hold of the
// stroke's own part stays.
func (in StrokeInput) notHeld(out StrokeOutcome) StrokeOutcome {
	out.Kind, out.Stretch = StrokeNotHeld, in.Parts
	if in.Held > 0 || (in.Held != 0 && !HoldIsOf(in.HeldPart, in.Part)) {
		out.Drops = []HoldDropped{{PayloadCode: in.HeldPart, Qty: int64(in.Held), Reason: HoldDropNoCarrier}}
		out.Hold, out.HoldPart = 0, ""
	}
	return out
}

// strict is the strict arm on a bound cart (splitStrict, then what the seat
// does with the rest): a stopped seat sends the rest to the stretch; beside
// another part's hold the rest drops (foreign_hold); a pile and rest past the
// cap are thrown away and the seat stops; otherwise the rest joins the hold.
func (in StrokeInput) strict(out StrokeOutcome) StrokeOutcome {
	s := splitStrict(in.Count, in.Held, in.HeldPart, in.Part, in.Parts, in.StrictPack(), in.HoldCap())
	out.Charge, out.OnCount, out.Drops = s.charge, true, s.drops
	out.Hold, out.HoldPart = s.hold, s.holdPart
	switch {
	case in.Stopped:
		out.Kind, out.Stretch = StrokeStrict, s.rest
	case s.foreign:
		out.Kind = StrokeStrict
		if s.rest > 0 {
			out.Drops = append(out.Drops, HoldDropped{PayloadCode: in.Part, Qty: int64(s.rest), Reason: HoldDropForeignHold})
		}
	case s.past:
		out.Kind, out.ThrownAway, out.ThrownAwayPart = StrokeThrownAway, s.hold, s.holdPart
		out.Hold, out.HoldPart, out.Stop, out.Stretch = 0, "", true, s.rest
		return out
	default:
		out.Kind, out.Hold = StrokeStrict, s.hold+s.rest
		if out.Hold > 0 {
			out.HoldPart = in.Part
		}
	}
	out.EndsStretch = out.Stretch == 0
	return out
}

// strictSplit is one strict stroke's division of a bound seat: what the cart
// takes (charge), the pile the seat keeps (hold of holdPart, before the
// stroke's rest joins it), the stroke's parts no cart takes (rest), whether the
// pile with that rest would pass the cap (past), whether the hold is another
// part's (foreign), and what was dropped on the way (drops).
type strictSplit struct {
	charge, hold, rest int
	holdPart           string
	foreign, past      bool
	drops              []HoldDropped
}

// splitStrict divides one stroke of parts on a bound strict seat: count is the
// cart's count, held and heldPart the hold, part the stroke's, pack the strict
// pack and capN the hold cap. The cart takes max(0, min(offered, pack-count)),
// so a count at or past the pack takes 0. A hold of another part is not
// offered (foreign). A hold of the part past capN is dropped whole (backstop).
// Otherwise the hold is offered with the stroke, pile first, and past reports
// that the pile left with the rest would pass capN.
func splitStrict(count, held int, heldPart, part string, parts, pack, capN int) strictSplit {
	room := max(0, pack-count)
	if held != 0 && !HoldIsOf(heldPart, part) {
		s := strictSplit{charge: min(parts, room), hold: held, holdPart: heldPart, foreign: true}
		s.rest = parts - s.charge
		return s
	}
	pile := held
	var s strictSplit
	if held > capN {
		s.drops = append(s.drops, HoldDropped{PayloadCode: heldPart, Qty: int64(held), Reason: HoldDropBackstop})
		pile = 0
	}
	s.charge = min(parts+pile, room)
	fromPile := min(pile, s.charge)
	s.hold, s.rest = pile-fromPile, parts-(s.charge-fromPile)
	if s.hold > 0 {
		s.holdPart = heldPart
	}
	s.past = s.hold+s.rest > capN
	return s
}
