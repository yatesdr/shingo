package protocol

import (
	"reflect"
	"testing"
)

// The rule's tests are properties over ranges, each written from the counting
// model (docs/uop-architecture.md), not from the rule's branches: a cart is
// never refused a stroke (it goes below zero and past its pack), strict stops
// at its pack, a seat sets aside at most its cap, past the cap the pile is
// thrown away and the seat stops, a stopped seat sets nothing aside, no cart
// is charged by guess, and a RELEASE declares full only inside the tolerance.
// Every band is taken at 1, 5, 10, 25 and 50 percent either side of the pack
// and of the hold limit. The settings are two strict seats (tolerance 0 and 5,
// hold limit 20), one whose limit is not below its pack, and loose claims.

// marginPcts are the margins every band is taken at.
var marginPcts = []int{1, 5, 10, 25, 50}

// around is v, its neighbours, and the values marginPcts either side of it,
// each margin at least one part.
func around(v int) []int {
	out := []int{v - 1, v, v + 1}
	for _, m := range marginPcts {
		d := max(1, v*m/100)
		out = append(out, v-d, v+d)
	}
	return out
}

// strictSettings are a strict produce seat of pack 100 at both tolerances in
// use and hold limit 20, and one whose limit is not below the pack (cap = pack).
var strictSettings = []CountSettings{
	{Role: ClaimRoleProduce, Pack: 100, Strict: true, HoldLimit: 20, TolerancePct: 0},
	{Role: ClaimRoleProduce, Pack: 100, Strict: true, HoldLimit: 20, TolerancePct: 5},
	{Role: ClaimRoleProduce, Pack: 132, Strict: true, HoldLimit: 0, TolerancePct: 0},
}

// looseSettings are produce seats the strict arm does not apply to.
var looseSettings = []CountSettings{
	{Role: ClaimRoleProduce, Pack: 100},
	{Role: ClaimRoleProduce, Pack: 132, HoldLimit: 20},
	{Role: ClaimRoleProduce, Pack: 0, Strict: true},
}

// placed is everything a produce stroke put somewhere: on the cart, in the
// hold, thrown away, in a drop row or in the no-cart stretch.
func placed(o StrokeOutcome) int {
	n := o.Charge + o.Hold + o.ThrownAway + o.Stretch
	for _, d := range o.Drops {
		n += int(d.Qty)
	}
	return n
}

// TestStroke_ConsumeChargesAnOpenCartOfItsPartAtAnyCount: a cart is never
// refused a stroke. An open cart of the stroke's part, recorded as it, as one
// of the claim's allowed parts, or recording no part, is drawn the whole share
// at any count, below zero and past its pack, whatever the strict settings say
// (they are a produce seat's).
func TestStroke_ConsumeChargesAnOpenCartOfItsPartAtAnyCount(t *testing.T) {
	t.Parallel()
	carts := []struct {
		part     string
		recorded bool
	}{{"SYN-C", true}, {"SYN-ALT", true}, {"", false}, {"SYN-OTHER", false}}
	for _, s := range append(append([]CountSettings{}, strictSettings...), looseSettings...) {
		s.Role = ClaimRoleConsume
		for _, count := range append(around(s.Pack), -50, 0, 1, 2*s.Pack) {
			for _, parts := range around(10) {
				for _, c := range carts {
					in := StrokeInput{CountSettings: s, Part: "SYN-C", AllowedParts: []string{"SYN-ALT"}, Parts: parts,
						CartPresent: true, CartPart: c.part, CartPartRecorded: c.recorded, Count: count}
					out := Stroke(in)
					if out.Kind != StrokeCharged || out.Charge != parts || out.Logged != 0 || out.Ledger != 0 {
						t.Fatalf("%+v at %d, cart %+v: %+v, want the cart charged %d", s, count, c, out, parts)
					}
				}
			}
		}
	}
}

// TestStroke_ConsumeWithNoOpenCartOfItsPartIsLogged: with no cart, a cart
// released empty, or a cart recorded as a part the claim does not take, the
// share is logged against the position and nothing is charged; a share of 0
// does nothing.
func TestStroke_ConsumeWithNoOpenCartOfItsPartIsLogged(t *testing.T) {
	t.Parallel()
	seats := map[string]StrokeInput{
		"no cart":           {},
		"released empty":    {CartPresent: true, CartClosed: true, CartPart: "SYN-C", CartPartRecorded: true},
		"another part":      {CartPresent: true, CartPart: "SYN-OTHER", CartPartRecorded: true},
		"known empty":       {CartPresent: true, CartPart: "", CartPartRecorded: true},
		"departed, coming":  {Departed: true, CartComing: true},
		"stopped, a hold 5": {Stopped: true, Held: 5, HeldPart: "SYN-C"},
	}
	for name, in := range seats {
		for _, parts := range append(around(100), 1) {
			in.CountSettings = CountSettings{Role: ClaimRoleConsume, Pack: 100, Strict: true, HoldLimit: 20}
			in.Part, in.Parts = "SYN-C", parts
			out := Stroke(in)
			if out.Kind != StrokeNoCart || out.Logged != parts || out.Charge != 0 || out.Hold != in.Held {
				t.Fatalf("%s, %d parts: %+v, want %d logged and nothing charged", name, parts, out, parts)
			}
		}
		in.Parts = 0
		if out := Stroke(in); out.Kind != StrokeNothing || out.Logged != 0 {
			t.Errorf("%s, 0 parts: %+v, want nothing", name, out)
		}
	}
}

// TestStroke_ANotStrictCartFillsPastItsPack: without the strict arm a bound
// produce cart takes every stroke at any count, past its pack, stopped or not,
// and a hold of its part rides onto it and clears; another part's hold stays
// where it is and is not charged.
func TestStroke_ANotStrictCartFillsPastItsPack(t *testing.T) {
	t.Parallel()
	for _, s := range looseSettings {
		for _, count := range append(around(max(s.Pack, 100)), 0, 3*max(s.Pack, 100)) {
			for _, parts := range around(10) {
				for _, h := range []struct {
					held int
					part string
				}{{0, ""}, {5, "SYN-P"}, {5, ""}, {5, "SYN-OLD"}} {
					for _, stopped := range []bool{false, true} {
						in := StrokeInput{CountSettings: s, Part: "SYN-P", Parts: parts, CartPresent: true, Count: count,
							Held: h.held, HeldPart: h.part, Stopped: stopped}
						out := Stroke(in)
						want, hold := parts, h.held
						if h.part != "SYN-OLD" {
							want, hold = parts+h.held, 0
						}
						if out.Kind != StrokeCharged || out.Charge != want || out.Hold != hold || out.Stop || out.ThrownAway != 0 {
							t.Fatalf("%+v at %d, %d parts, hold %+v, stopped %t: %+v, want %d charged and a hold of %d",
								s, count, parts, h, stopped, out, want, hold)
						}
					}
				}
			}
		}
	}
}

// TestStroke_StrictStopsAtItsPack: a strict cart takes what fits under its
// pack and no more, the seat's hold of the part offered first; the rest is held
// for the next cart within the cap, and past the cap the pile is thrown away and
// the seat stops. Nothing is lost: the cart, the hold, the throw-away and the
// stretch account for the stroke and the hold it found.
func TestStroke_StrictStopsAtItsPack(t *testing.T) {
	t.Parallel()
	for _, s := range strictSettings {
		capN := s.HoldCap()
		for _, count := range append(around(s.Pack), 0, 2*s.Pack) {
			for _, parts := range append(around(capN), around(10)...) {
				for _, held := range []int{0, capN / 2, capN} {
					in := StrokeInput{CountSettings: s, Part: "SYN-P", Parts: parts, CartPresent: true, Count: count,
						Held: held, HeldPart: "SYN-P"}
					out := Stroke(in)
					room := max(0, s.Pack-count)
					if out.Charge != min(parts+held, room) || !out.OnCount {
						t.Fatalf("%+v at %d, hold %d, %d parts: charge %d, want what fits under the pack, %d",
							s, count, held, parts, out.Charge, min(parts+held, room))
					}
					if count+out.Charge > max(count, s.Pack) {
						t.Fatalf("%+v at %d: a stroke took the cart to %d, past its pack", s, count, count+out.Charge)
					}
					if out.Hold > capN {
						t.Fatalf("%+v at %d, hold %d, %d parts: a hold of %d, past the cap %d", s, count, held, parts, out.Hold, capN)
					}
					if got := placed(out); got != parts+held {
						t.Fatalf("%+v at %d, hold %d, %d parts: %+v places %d, want %d", s, count, held, parts, out, got, parts+held)
					}
					if past := parts+held-out.Charge > capN; past != (out.Kind == StrokeThrownAway) || past != out.Stop {
						t.Fatalf("%+v at %d, hold %d, %d parts: %+v, past the cap %t", s, count, held, parts, out, past)
					}
				}
			}
		}
	}
}

// TestStroke_AHoldPastTheCapIsNeverOffered: a pile of the part already past
// the cap when a strict cart arrives (the hold limit lowered under it) is
// dropped whole as a backstop and never charged; the cart takes only the
// stroke, up to its pack.
func TestStroke_AHoldPastTheCapIsNeverOffered(t *testing.T) {
	t.Parallel()
	for _, s := range strictSettings {
		capN := s.HoldCap()
		for _, held := range around(capN + capN/2) {
			if held <= capN {
				continue
			}
			for _, count := range around(s.Pack / 2) {
				for _, parts := range around(10) {
					in := StrokeInput{CountSettings: s, Part: "SYN-P", Parts: parts, CartPresent: true, Count: count,
						Held: held, HeldPart: "SYN-P"}
					out := Stroke(in)
					if out.Charge != min(parts, s.Pack-count) || len(out.Drops) == 0 ||
						out.Drops[0].Reason != HoldDropBackstop || int(out.Drops[0].Qty) != held {
						t.Fatalf("%+v at %d, hold %d past the cap %d, %d parts: %+v, want the pile dropped as a backstop",
							s, count, held, capN, parts, out)
					}
				}
			}
		}
	}
}

// TestStroke_TheHoldNeverPassesTheCap: on every produce seat, bound or not,
// strict or not, stopped or not, a cart coming or not, a seat whose hold of the
// stroke's part is within the cap is within it after the stroke, and nothing
// is lost: what the stroke and the hold were is on the cart, in the hold,
// thrown away, dropped or in the stretch. The one arm that places a stroke
// nowhere, a cart coming beside another part's hold, is excluded by name.
func TestStroke_TheHoldNeverPassesTheCap(t *testing.T) {
	t.Parallel()
	for _, s := range append(append([]CountSettings{}, strictSettings...), looseSettings[:2]...) {
		capN := s.HoldCap()
		for _, seat := range produceSeats() {
			for _, held := range around(capN) {
				if held < 0 || held > capN {
					continue
				}
				for _, parts := range append(around(capN-held+1), 1, 0) {
					if parts < 0 {
						continue
					}
					in := seat
					in.CountSettings, in.Part, in.Parts = s, "SYN-P", parts
					in.Held, in.HeldPart = held, "SYN-P"
					out := Stroke(in)
					if out.Hold > capN {
						t.Fatalf("%+v, %+v: a hold of %d, past the cap %d", s, in, out.Hold, capN)
					}
					if got := placed(out); got != parts+held {
						t.Fatalf("%+v, %+v: %+v places %d of %d", s, in, out, got, parts+held)
					}
				}
			}
		}
	}
	beside := StrokeInput{CountSettings: looseSettings[0], Part: "SYN-P", Parts: 3, CartComing: true, Held: 5, HeldPart: "SYN-OLD"}
	if out := Stroke(beside); out.Kind != StrokeBesideOtherHold || placed(out) != 5 || !out.EndsStretch {
		t.Errorf("a cart coming beside another part's hold: %+v, want the stroke placed nowhere and the stretch ended", out)
	}
}

// produceSeats are the produce seat states every stroke property runs over.
func produceSeats() []StrokeInput {
	var out []StrokeInput
	for _, bound := range []bool{false, true} {
		for _, stopped := range []bool{false, true} {
			for _, coming := range []bool{false, true} {
				for _, departed := range []bool{false, true} {
					if bound && departed {
						continue
					}
					for _, count := range []int{0, 99, 100, 150} {
						if !bound && count != 0 {
							continue
						}
						out = append(out, StrokeInput{CartPresent: bound, Stopped: stopped, CartComing: coming,
							Departed: departed, Count: count})
					}
				}
			}
		}
	}
	return out
}

// TestStroke_PastTheCapThePileIsThrownAwayAndTheSeatStops: an unbound seat
// that sets a stroke aside (a cart coming, or between carts with nothing
// coming) holds it while the pile stays within the cap; the stroke that would
// take it past throws the whole pile away, stops the seat and joins the
// stretch. Between carts the seat also forgets the departure, so the next cart
// starts it afresh.
func TestStroke_PastTheCapThePileIsThrownAwayAndTheSeatStops(t *testing.T) {
	t.Parallel()
	for _, s := range append(append([]CountSettings{}, strictSettings...), looseSettings[:2]...) {
		capN := s.HoldCap()
		for _, betweenCarts := range []bool{false, true} {
			for _, held := range around(capN) {
				if held < 0 || held > capN {
					continue
				}
				for _, parts := range append(around(capN-held), 1) {
					if parts <= 0 {
						continue
					}
					in := StrokeInput{CountSettings: s, Part: "SYN-P", Parts: parts, Held: held, HeldPart: "SYN-P",
						CartComing: !betweenCarts, Departed: betweenCarts}
					out := Stroke(in)
					if held+parts <= capN {
						if out.Kind != StrokeHeld || out.Hold != held+parts || out.Stop {
							t.Fatalf("%+v between carts %t, hold %d, %d parts: %+v, want held to %d", s, betweenCarts, held, parts, out, held+parts)
						}
						continue
					}
					if out.Kind != StrokeThrownAway || out.ThrownAway != held || out.Stretch != parts || !out.Stop ||
						out.Hold != 0 || out.ForgetDeparture != betweenCarts {
						t.Fatalf("%+v between carts %t, hold %d, %d parts: %+v, want the pile of %d thrown away and the seat stopped",
							s, betweenCarts, held, parts, out, held)
					}
				}
			}
		}
	}
}

// TestStroke_AStoppedSeatSetsNothingAside: a stopped seat's hold never grows.
// Unbound, the whole stroke joins the stretch whatever is coming; at a bound
// strict cart, the cart takes what fits and the rest joins the stretch.
func TestStroke_AStoppedSeatSetsNothingAside(t *testing.T) {
	t.Parallel()
	for _, s := range append(append([]CountSettings{}, strictSettings...), looseSettings...) {
		for _, seat := range produceSeats() {
			if !seat.Stopped || (seat.CartPresent && s.StrictPack() == 0) {
				continue
			}
			for _, held := range []int{0, 3} {
				for _, parts := range around(s.HoldCap() + 1) {
					if parts <= 0 {
						continue
					}
					in := seat
					in.CountSettings, in.Part, in.Parts, in.Held, in.HeldPart = s, "SYN-P", parts, held, "SYN-P"
					out := Stroke(in)
					if out.Hold > held || out.Stop || out.ThrownAway != 0 {
						t.Fatalf("%+v, %+v: %+v, want nothing more set aside", s, in, out)
					}
					if !seat.CartPresent && (out.Kind != StrokeStopped || out.Stretch != parts) {
						t.Fatalf("%+v, %+v: %+v, want the whole stroke in the stretch", s, in, out)
					}
				}
			}
		}
	}
}

// TestStroke_NothingComingAndNotBetweenCartsHoldsNothing: an unbound seat
// with no cart coming whose last cart did not depart through Shingo sets
// nothing aside: the stroke joins the stretch and a standing pile drops
// (no_carrier), whatever its part.
func TestStroke_NothingComingAndNotBetweenCartsHoldsNothing(t *testing.T) {
	t.Parallel()
	for _, s := range append(append([]CountSettings{}, strictSettings...), looseSettings...) {
		for _, held := range around(s.HoldCap()) {
			if held < 0 {
				continue
			}
			for _, part := range []string{"SYN-P", "SYN-OLD", ""} {
				for _, parts := range around(10) {
					in := StrokeInput{CountSettings: s, Part: "SYN-P", Parts: parts, Held: held, HeldPart: part}
					out := Stroke(in)
					if out.Kind != StrokeNotHeld || out.Stretch != parts || out.Hold != 0 || out.Stop {
						t.Fatalf("%+v, hold %d of %q, %d parts: %+v, want the stroke in the stretch and no hold", s, held, part, parts, out)
					}
					if held > 0 && (len(out.Drops) != 1 || out.Drops[0].Reason != HoldDropNoCarrier || int(out.Drops[0].Qty) != held) {
						t.Fatalf("%+v, hold %d of %q: drops %+v, want the pile dropped as no_carrier", s, held, part, out.Drops)
					}
				}
			}
		}
	}
}

// TestStroke_WrongPartChargesNoCart: no cart is charged by guess. A stroke of
// a part no one style makes, or of another style's part at a seat whose part
// differs (off-plan), goes to the ledger at any seat, with or without a cart,
// whatever the cart's part; a stroke of its cart's part (a person's Charge, an
// off-plan stroke at a common seat) goes there unless the cart is of its part,
// and then it is the plan's stroke at that seat, outcome for outcome. Before,
// an off-plan stroke charged a cart of its part at any seat.
func TestStroke_WrongPartChargesNoCart(t *testing.T) {
	t.Parallel()
	carts := []struct {
		name    string
		in      StrokeInput
		itsPart bool
	}{
		{"no cart", StrokeInput{}, false},
		{"another part", StrokeInput{CartPresent: true, CartPart: "SYN-OTHER", CartPartRecorded: true}, false},
		{"a known empty", StrokeInput{CartPresent: true, CartPartRecorded: true}, false},
		{"the running part, unrecorded", StrokeInput{CartPresent: true, CartPart: "SYN-OTHER"}, false},
		{"its part", StrokeInput{CartPresent: true, CartPart: "SYN-K", CartPartRecorded: true}, true},
		{"an allowed part", StrokeInput{CartPresent: true, CartPart: "SYN-ALT", CartPartRecorded: true}, true},
		{"its part, released empty", StrokeInput{CartPresent: true, CartClosed: true, CartPart: "SYN-K", CartPartRecorded: true}, true},
	}
	for _, plc := range []PLCPart{PLCPartOther, PLCPartItsCart} {
		noPart := StrokeInput{CountSettings: strictSettings[0], Parts: 4, PLCPart: plc, CartPresent: true}
		if out := Stroke(noPart); out.Kind != StrokeWrongPart || out.Ledger != 4 {
			t.Errorf("%q at a claim and a cart of no part: %+v, want 4 to the ledger", plc, out)
		}
	}
	for _, role := range []ClaimRole{ClaimRoleConsume, ClaimRoleProduce} {
		for _, s := range strictSettings {
			s.Role = role
			for _, c := range carts {
				for _, count := range around(s.Pack) {
					for _, parts := range around(10) {
						in := c.in
						in.CountSettings, in.Part, in.AllowedParts, in.Parts, in.Count = s, "SYN-K", []string{"SYN-ALT"}, parts, count
						in.PLCPart = PLCPartUnplaced
						if out := Stroke(in); out.Kind != StrokeWrongPart || out.Ledger != parts || out.Charge != 0 || out.Hold != in.Held {
							t.Fatalf("%s %s, unplaced: %+v, want %d to the ledger", role, c.name, out, parts)
						}
						in.PLCPart = PLCPartOther
						if out := Stroke(in); out.Kind != StrokeWrongPart || out.Ledger != parts || out.Charge != 0 || out.Hold != in.Held {
							t.Fatalf("%s %s, off-plan: %+v, want %d to the ledger and no cart charged", role, c.name, out, parts)
						}
						in.PLCPart = PLCPartItsCart
						got := Stroke(in)
						in.PLCPart = PLCPartPlanned
						plan := Stroke(in)
						switch {
						case !c.itsPart && (got.Kind != StrokeWrongPart || got.Ledger != parts || got.Charge != 0):
							t.Fatalf("%s %s, a stroke of its cart's part: %+v, want %d to the ledger", role, c.name, got, parts)
						case c.itsPart && !reflect.DeepEqual(got, plan):
							t.Fatalf("%s %s, a stroke of its cart's part: %+v, want the plan's outcome %+v", role, c.name, got, plan)
						}
					}
				}
			}
		}
	}
}

// TestStroke_CartComingIsReadOnlyWhereItIsAsked: where NeedsCartComing says
// no, the answer does not move the outcome, so a reader that must ask (a
// statement) asks only there; and it is asked only of an unbound produce seat,
// not stopped, with parts to place.
func TestStroke_CartComingIsReadOnlyWhereItIsAsked(t *testing.T) {
	t.Parallel()
	for _, role := range []ClaimRole{ClaimRoleConsume, ClaimRoleProduce} {
		for _, s := range append(append([]CountSettings{}, strictSettings...), looseSettings...) {
			s.Role = role
			for _, seat := range produceSeats() {
				for _, plc := range []PLCPart{PLCPartPlanned, PLCPartOther, PLCPartUnplaced, PLCPartItsCart} {
					for _, parts := range []int{0, 1, 25} {
						for _, held := range []int{0, 5, 30} {
							in := seat
							in.CountSettings, in.Part, in.Parts, in.PLCPart, in.Held, in.HeldPart = s, "SYN-P", parts, plc, held, "SYN-P"
							in.CartPart, in.CartPartRecorded = "SYN-P", true
							asked := in.NeedsCartComing()
							yes, no := in, in
							yes.CartComing, no.CartComing = true, false
							if !asked && !reflect.DeepEqual(Stroke(yes), Stroke(no)) {
								t.Fatalf("%+v: not asked, and the answer moved the outcome: %+v against %+v", in, Stroke(yes), Stroke(no))
							}
							if asked && (role != ClaimRoleProduce || in.CartPresent || in.Stopped || parts == 0 || plc == PLCPartUnplaced ||
								plc == PLCPartOther) {
								t.Fatalf("%+v: asked whether a cart is coming", in)
							}
						}
					}
				}
			}
		}
	}
}

// TestCountSettings_WhichSettingsApply: the strict pack applies only to a
// produce seat with strict_pack and a pack; the hold limit caps the hold only
// under it and only below the pack; the tolerance is a whole number of parts,
// at least one, at most the percent typed.
func TestCountSettings_WhichSettingsApply(t *testing.T) {
	t.Parallel()
	for _, pack := range []int{0, 10, 100, 132} {
		for _, limit := range append(around(20), 0, pack, pack+1) {
			for _, pct := range []int{0, 1, 5, 10, 20} {
				for _, role := range []ClaimRole{ClaimRoleConsume, ClaimRoleProduce} {
					for _, strict := range []bool{false, true} {
						s := CountSettings{Role: role, Pack: pack, Strict: strict, HoldLimit: limit, TolerancePct: pct}
						applies := strict && role == ClaimRoleProduce && pack > 0
						if got := s.StrictPack(); (got != 0) != applies || (applies && got != pack) {
							t.Fatalf("%+v: strict pack %d", s, got)
						}
						wantCap := pack
						if applies && limit > 0 && limit < pack {
							wantCap = limit
						}
						if s.HoldCap() != wantCap {
							t.Fatalf("%+v: hold cap %d, want %d", s, s.HoldCap(), wantCap)
						}
						tol := s.Tolerance()
						if !applies || pct == 0 {
							if tol != 0 {
								t.Fatalf("%+v: tolerance %d, want none", s, tol)
							}
							continue
						}
						if tol < 1 || (pack*pct >= 100 && tol*100 > pack*pct) || (tol+1)*100 <= pack*pct {
							t.Fatalf("%+v: tolerance %d, want the percent of the pack rounded down, at least 1", s, tol)
						}
					}
				}
			}
		}
	}
}

// TestRelease_DeclaresFullOnlyInsideTheTolerance: a RELEASE ships its count
// unless the cart is strict and short of its pack; short by no more than the
// tolerance it is declared full at the pack, short by more it ships short. A
// person's RELEASE FULL declares any strict cart short of its pack full. A
// count at or past the pack, or none, is never declared. Tolerance 0 never
// declares; tolerance 5 of 100 declares 95 to 99.
func TestRelease_DeclaresFullOnlyInsideTheTolerance(t *testing.T) {
	t.Parallel()
	for _, s := range append(append([]CountSettings{}, strictSettings...), looseSettings...) {
		for _, pct := range []int{0, 1, 5, 10, 20} {
			s.TolerancePct = pct
			for _, role := range []ClaimRole{ClaimRoleConsume, ClaimRoleProduce} {
				s.Role = role
				pack := s.StrictPack()
				declaredBelow := -1
				for _, count := range append(around(max(s.Pack, 100)), -1, 0, 1) {
					out := Release(s, count)
					short := pack > 0 && count > 0 && count < pack
					if !short {
						if out.Kind != ReleaseAsCounted || out.DeclaredAt(false) != 0 || out.DeclaredAt(true) != 0 {
							t.Fatalf("%+v at %d: %+v, want it shipped as counted", s, count, out)
						}
						continue
					}
					if out.DeclaredAt(true) != pack {
						t.Fatalf("%+v at %d: RELEASE FULL declares %d, want the pack %d", s, count, out.DeclaredAt(true), pack)
					}
					inside := pct > 0 && (pack-count) <= max(1, pack*pct/100)
					if inside != (out.Kind == ReleaseDeclaredFull) || inside != (out.DeclaredAt(false) == pack) ||
						!inside != (out.Kind == ReleaseShort) {
						t.Fatalf("%+v at %d: %+v, inside the tolerance %t", s, count, out, inside)
					}
					if inside && (declaredBelow < 0 || count < declaredBelow) {
						declaredBelow = count
					}
				}
				if pack > 0 && declaredBelow >= 0 {
					for c := declaredBelow; c < pack; c++ {
						if Release(s, c).Kind != ReleaseDeclaredFull {
							t.Fatalf("%+v: declared at %d and not at %d, nearer the pack", s, declaredBelow, c)
						}
					}
				}
			}
		}
	}
	t0, t5 := strictSettings[0], strictSettings[1]
	for count, want := range map[int][2]ReleaseKind{
		94: {ReleaseShort, ReleaseShort}, 95: {ReleaseShort, ReleaseDeclaredFull},
		99: {ReleaseShort, ReleaseDeclaredFull}, 100: {ReleaseAsCounted, ReleaseAsCounted},
	} {
		if got := [2]ReleaseKind{Release(t0, count).Kind, Release(t5, count).Kind}; got != want {
			t.Errorf("at %d: tolerance 0 and 5 say %v, want %v", count, got, want)
		}
	}
}

// TestStroke_OutcomesNameTheirArm: every arm's name is a distinct non-empty
// word, so a draw that records it can be read back without the code.
func TestStroke_OutcomesNameTheirArm(t *testing.T) {
	t.Parallel()
	seen := map[StrokeKind]bool{}
	for _, k := range []StrokeKind{StrokeNothing, StrokeCharged, StrokeStrict, StrokeHeld, StrokeThrownAway, StrokeStopped,
		StrokeNotHeld, StrokeBesideOtherHold, StrokeNoCart, StrokeWrongPart} {
		if k == "" || seen[k] {
			t.Errorf("arm %q is empty or named twice", k)
		}
		seen[k] = true
	}
	if CountRuleVersion < 1 {
		t.Errorf("CountRuleVersion %d: a draw records it, so it starts at 1", CountRuleVersion)
	}
}
