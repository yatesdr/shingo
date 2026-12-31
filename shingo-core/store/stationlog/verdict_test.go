package stationlog

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"shingo/protocol"
)

// The draw every named case judges is row 100 of era 1. A placement is
// "after" it when its applied row is 100 or more in era 1, "before" when its
// stamp is at or below the draw's told stamp, and unordered otherwise.
const (
	caseEra = 1
	caseID  = 100
)

// arrival, leave and reseat are placements at the draw's node with an applied
// row below the draw: unordered unless their stamp is at or below the told
// stamp.
func arrival(seq, cart int64, part string) NodePlacement {
	return NodePlacement{Seq: seq, Cart: cart, Part: part, Side: Arrived, Robot: true, Recorded: true, Era: caseEra,
		Applied: 50}
}

func leave(seq, cart int64) NodePlacement {
	return NodePlacement{Seq: seq, Cart: cart, Part: "P", Side: Left, Recorded: true, Era: caseEra, Applied: 50}
}

func reseat(seq, cart int64) NodePlacement {
	return NodePlacement{Seq: seq, Cart: cart, Part: "P", Side: Reseated, Recorded: true, Era: caseEra, Applied: 50}
}

// applied is p after the draw: Core applied the draw's row before the move.
func applied(p NodePlacement) NodePlacement { p.Applied = caseID; return p }

func upgrade(p NodePlacement) NodePlacement { p.Upgrade = true; return p }

// byHand is p as a person's move on the bins page wrote it, or a bin made at
// the node: no robot landed it.
func byHand(p NodePlacement) NodePlacement { p.Robot = false; return p }

// draw is a draw of part P charging cart 7 at told stamp 10, Core's lowest
// stamp 1, with ps at its node. A told stamp above every placement at the
// node is row 1, so a case judged against before-placements alone is told
// the stamp of the latest of them.
func draw(ps ...NodePlacement) DrawFacts {
	return DrawFacts{Era: caseEra, ID: caseID, Told: new(int64(10)), Effect: EffectCart, Cart: 7, Parts: []string{"P"},
		Placements: ps, LowestStamp: 1}
}

// TestWhoseParts_EachRowAndEachBoundary is one named case per row of the table
// (docs/uop-architecture.md, "Whose parts") and one per boundary between
// neighbouring rows: two inputs that differ in the one fact the boundary
// reads. The seat holds cart 7 of part P, landed at stamp 5 (before the draw)
// unless a case says otherwise.
func TestWhoseParts_EachRowAndEachBoundary(t *testing.T) {
	t.Parallel()
	landed7 := arrival(5, 7, "P")
	with := func(d DrawFacts, f func(*DrawFacts)) DrawFacts { f(&d); return d }
	cases := []struct {
		name string
		d    DrawFacts
		want Verdict
	}{
		{"row 0: a seat with no told stamp stands, not judged",
			with(draw(leave(20, 7)), func(d *DrawFacts) { d.Told = nil }), Verdict{Row: 0, Stands: true}},
		{"0|1: a told stamp above every placement at the node is row 1",
			with(draw(landed7, leave(20, 7)), func(d *DrawFacts) { d.Told = new(int64(41)) }),
			Verdict{Row: 1, Stands: true, StaySeq: 41}},
		{"row 1: a restored Core stands on the Edge's word",
			with(draw(landed7), func(d *DrawFacts) { d.Told = new(int64(50)) }),
			Verdict{Row: 1, Stands: true, StaySeq: 50}},
		{"row 1: a told stamp above Core's lowest at a node with no placement",
			with(draw(), func(d *DrawFacts) { d.LowestStamp = 9 }), Verdict{Row: 1, Stands: true, StaySeq: 10}},
		{"1|2: a told stamp at the node's highest placement is judged (row 2 here)",
			with(draw(landed7), func(d *DrawFacts) { d.Told, d.CatchUp, d.ToldBefore = new(int64(5)), true, nil }),
			Verdict{Row: 2, Flagged: true, CatchUp: true}},
		{"1|4: a told stamp at or below Core's lowest, from before its placements, is judged (row 4)",
			with(draw(), func(d *DrawFacts) { d.LowestStamp = 10 }), Verdict{Row: 4, Flagged: true, CorrectTo: new(int64(0))}},
		{"1|7: a told stamp below a later placement at the node is judged, though Core holds none at it (row 7)",
			with(draw(landed7, leave(20, 7)), func(d *DrawFacts) { d.Told = new(int64(15)) }),
			Verdict{Row: 7, Waits: true, Ends: &NodePlacement{Seq: 20, Cart: 7, Part: "P", Side: Left, Recorded: true,
				Era: caseEra, Applied: 50}, StaySeq: 5}},
		{"row 2: a catch-up that charged a cart with only its lift unordered: no arrival, flagged",
			with(draw(landed7, leave(20, 7)), func(d *DrawFacts) { d.CatchUp, d.ToldBefore = true, new(int64(10)) }),
			Verdict{Row: 2, Flagged: true, CatchUp: true}},
		{"row 2: a no-cart catch-up with one arrival of its part unordered is charged to it",
			with(draw(arrival(20, 9, "P")), func(d *DrawFacts) {
				d.CatchUp, d.ToldBefore, d.Effect, d.Cart = true, new(int64(10)), EffectNoCart, 0
			}), Verdict{Row: 2, ChargeTo: 9, StaySeq: 20, CatchUp: true}},
		{"row 2: a catch-up across one swap the seat was told of is charged to the cart that arrived",
			with(draw(arrival(3, 8, "P"), leave(4, 8), landed7), func(d *DrawFacts) {
				d.Told, d.CatchUp, d.ToldBefore = new(int64(5)), true, new(int64(3))
			}), Verdict{Row: 2, ChargeTo: 7, StaySeq: 5, CatchUp: true}},
		{"row 2: a catch-up across one swap the seat was not told of is charged to the cart that arrived",
			with(draw(arrival(3, 8, "P"), leave(4, 8), arrival(5, 9, "P")), func(d *DrawFacts) {
				d.Told, d.CatchUp, d.ToldBefore, d.Cart = new(int64(3)), true, new(int64(3)), 8
			}), Verdict{Row: 2, ChargeTo: 9, StaySeq: 5, CatchUp: true}},
		{"row 2: two arrivals in the stretch: flagged",
			with(draw(arrival(3, 8, "P"), leave(4, 8), arrival(5, 9, "P"), leave(6, 9), arrival(8, 7, "P")),
				func(d *DrawFacts) { d.Told, d.CatchUp, d.ToldBefore = new(int64(8)), true, new(int64(3)) }),
			Verdict{Row: 2, Flagged: true, CatchUp: true}},
		{"row 2: the one arrival carries another part: flagged",
			with(draw(arrival(3, 8, "P"), leave(4, 8), arrival(5, 7, "Q")), func(d *DrawFacts) {
				d.Told, d.CatchUp, d.ToldBefore = new(int64(5)), true, new(int64(3))
			}), Verdict{Row: 2, Flagged: true, CatchUp: true}},
		{"row 2: the one arrival a person moved by hand: flagged",
			with(draw(arrival(3, 8, "P"), leave(4, 8), byHand(landed7)), func(d *DrawFacts) {
				d.Told, d.CatchUp, d.ToldBefore = new(int64(5)), true, new(int64(3))
			}), Verdict{Row: 2, Flagged: true, CatchUp: true}},
		{"row 2: the one arrival left again inside the stretch: flagged",
			with(draw(arrival(3, 8, "P"), leave(4, 8), arrival(5, 9, "P"), leave(6, 9)), func(d *DrawFacts) {
				d.Told, d.CatchUp, d.ToldBefore, d.Cart = new(int64(3)), true, new(int64(3)), 8
			}), Verdict{Row: 2, Flagged: true, CatchUp: true}},
		{"row 2: one arrival, but the Edge kept no told stamp before the stop: flagged",
			with(draw(arrival(3, 8, "P"), leave(4, 8), landed7), func(d *DrawFacts) {
				d.Told, d.CatchUp, d.ToldBefore = new(int64(5)), true, nil
			}), Verdict{Row: 2, Flagged: true, CatchUp: true}},
		{"row 2: the one arrival is after the draw, not in its stretch: flagged",
			with(draw(arrival(3, 8, "P"), leave(4, 8), applied(arrival(5, 9, "P"))), func(d *DrawFacts) {
				d.Told, d.CatchUp, d.ToldBefore, d.Cart = new(int64(3)), true, new(int64(3)), 8
			}), Verdict{Row: 2, Flagged: true, CatchUp: true}},
		{"2|3: a catch-up with nothing unordered and no word since the stop stands",
			with(draw(landed7), func(d *DrawFacts) { d.Told, d.CatchUp, d.ToldBefore = new(int64(5)), true, new(int64(5)) }),
			Verdict{Row: 3, Stands: true, StaySeq: 5}},
		{"2|3: a held catch-up is not row 2",
			with(draw(landed7), func(d *DrawFacts) {
				d.Told, d.CatchUp, d.ToldBefore, d.Effect = new(int64(5)), true, nil, EffectNone
			}), Verdict{Row: 3, Stands: true, StaySeq: 5}},
		{"row 3: nothing unordered and the seat's cart is Core's",
			draw(landed7, applied(leave(20, 7))), Verdict{Row: 3, Stands: true, StaySeq: 5}},
		{"row 3: the upgrade's row is before whatever its stamp",
			draw(upgrade(arrival(30, 7, "P"))), Verdict{Row: 3, Stands: true, StaySeq: 30}},
		{"row 3: a reseat of the seat's cart is not unordered",
			draw(landed7, reseat(20, 7)), Verdict{Row: 3, Stands: true, StaySeq: 5}},
		{"3|4: Core has another cart there (row 4: a charge is flagged)",
			with(draw(landed7, arrival(8, 8, "P")), func(d *DrawFacts) { d.Told = new(int64(8)) }),
			Verdict{Row: 4, Flagged: true, CorrectTo: new(int64(8))}},
		{"row 4: a held draw at a seat Core corrects stands",
			with(draw(arrival(8, 8, "P")), func(d *DrawFacts) { d.Told, d.Effect = new(int64(8)), EffectNone }),
			Verdict{Row: 4, Stands: true, CorrectTo: new(int64(8))}},
		{"row 4: a no-cart draw where Core has a cart is flagged",
			with(draw(arrival(8, 8, "P")), func(d *DrawFacts) { d.Told, d.Effect, d.Cart = new(int64(8)), EffectNoCart, 0 }),
			Verdict{Row: 4, Flagged: true, CorrectTo: new(int64(8))}},
		{"row 4: a seat holding a cart Core took off is corrected to none",
			with(draw(landed7, leave(9, 7)), func(d *DrawFacts) { d.Told = new(int64(9)) }),
			Verdict{Row: 4, Flagged: true, CorrectTo: new(int64(0))}},
		{"4|5: one arrival of its part unordered at an empty seat (row 5)",
			with(draw(leave(9, 8), arrival(20, 9, "P")), func(d *DrawFacts) { d.Effect, d.Cart = EffectNoCart, 0 }),
			Verdict{Row: 5, ChargeTo: 9, StaySeq: 20}},
		{"row 5: an arrival a person moved by hand takes it as before (CS63: row 5 is unchanged)",
			with(draw(leave(9, 8), byHand(arrival(20, 9, "P"))), func(d *DrawFacts) { d.Effect, d.Cart = EffectNoCart, 0 }),
			Verdict{Row: 5, ChargeTo: 9, StaySeq: 20}},
		{"row 5: an alternate part of the claim takes it",
			with(draw(arrival(20, 9, "ALT")), func(d *DrawFacts) {
				d.Effect, d.Cart, d.Parts = EffectNoCart, 0, []string{"P", "ALT"}
			}), Verdict{Row: 5, ChargeTo: 9, StaySeq: 20}},
		{"5|6: the arrival carries another part (row 6)",
			with(draw(arrival(20, 9, "Q")), func(d *DrawFacts) { d.Effect, d.Cart = EffectNoCart, 0 }),
			Verdict{Row: 6, Stands: true}},
		{"5|6: a draw that moved nothing (a wrong part) is not charged to the arrival (row 6)",
			with(draw(leave(9, 8), arrival(20, 9, "P")), func(d *DrawFacts) { d.Effect, d.Cart = EffectNone, 0 }),
			Verdict{Row: 6, Stands: true}},
		{"5|6: Core had a cart before the arrival (row 6)",
			with(draw(arrival(8, 8, "P"), arrival(20, 9, "P")), func(d *DrawFacts) { d.Effect, d.Cart = EffectNoCart, 0 }),
			Verdict{Row: 6, Stands: true}},
		{"row 6: a held draw with placements unordered stands",
			with(draw(landed7, leave(20, 7), arrival(21, 9, "P")), func(d *DrawFacts) { d.Effect = EffectNone }),
			Verdict{Row: 6, Stands: true}},
		{"6|7: a charge with only its cart's lift unordered waits (row 7)",
			draw(landed7, leave(20, 7)), Verdict{Row: 7, Waits: true, Ends: &NodePlacement{Seq: 20, Cart: 7, Part: "P",
				Side: Left, Recorded: true, Era: caseEra, Applied: 50}, StaySeq: 5}},
		{"row 7: another cart's arrival ends the seat cart's stay",
			draw(landed7, arrival(20, 9, "P")), Verdict{Row: 7, Waits: true, Ends: &NodePlacement{Seq: 20, Cart: 9,
				Part: "P", Side: Arrived, Robot: true, Recorded: true, Era: caseEra, Applied: 50}, StaySeq: 5}},
		{"7|8: the lift and the next landing unordered (row 8)",
			draw(landed7, leave(20, 7), arrival(21, 9, "P")), Verdict{Row: 8, Flagged: true}},
		{"7|8: a leave of another cart is not the end of this one's stay (row 8)",
			draw(landed7, leave(20, 8)), Verdict{Row: 8, Flagged: true}},
		{"7|8: a lift unordered when Core never held the cart there (row 8)",
			draw(leave(20, 7)), Verdict{Row: 8, Flagged: true}},
		{"row 8: a placement in an earlier era is not after the draw",
			draw(landed7, NodePlacement{Seq: 20, Cart: 7, Side: Left, Recorded: true, Era: 0, Applied: 500},
				arrival(21, 9, "P")), Verdict{Row: 8, Flagged: true}},
		{"row 8: a placement in a later era (Core's, above the draw's) is not after the draw",
			draw(landed7, NodePlacement{Seq: 20, Cart: 7, Side: Left, Recorded: true, Era: caseEra + 1, Applied: 500},
				arrival(21, 9, "P")), Verdict{Row: 8, Flagged: true}},
	}
	for _, c := range cases {
		if got := whoseParts(c.d); !verdictsEqual(got, c.want) {
			t.Errorf("%s:\n got  %s\n want %s", c.name, showVerdict(got), showVerdict(c.want))
		}
	}
}

func verdictsEqual(a, b Verdict) bool { return showVerdict(a) == showVerdict(b) }

// showStamp is a stamp for a failure's text: "none" for nil.
func showStamp(s *int64) string {
	if s == nil {
		return "none"
	}
	return fmt.Sprint(*s)
}

func showVerdict(v Verdict) string {
	s := fmt.Sprintf("row %d stands=%t chargeTo=%d waits=%t flagged=%t stay=%d catchUp=%t", v.Row, v.Stands, v.ChargeTo,
		v.Waits, v.Flagged, v.StaySeq, v.CatchUp)
	if v.CorrectTo != nil {
		s += fmt.Sprintf(" correctTo=%d", *v.CorrectTo)
	}
	if v.Ends != nil {
		s += fmt.Sprintf(" lift=%+v", *v.Ends)
	}
	return s
}

// TestEffectOf_AWrongPartMovesNothing: what a draw did and how many parts,
// read from the count rule's own outcome (protocol.Stroke, CountRuleVersion
// 2). A stroke of a part no style makes, or of another style's part, goes to
// the ledger and moves nothing, with a cart at the seat or without one, as
// does a stroke of its own part that finds only a cart of another part; a
// charge moves its cart; a stroke with no cart is logged.
func TestEffectOf_AWrongPartMovesNothing(t *testing.T) {
	t.Parallel()
	consume := protocol.CountSettings{Role: protocol.ClaimRoleConsume}
	for _, c := range []struct {
		name   string
		in     protocol.StrokeInput
		effect Effect
		n      int
	}{
		{"no style's part, a cart at the seat", protocol.StrokeInput{CountSettings: consume, Part: "P", Parts: 3,
			PLCPart: protocol.PLCPartUnplaced, CartPresent: true, CartPart: "P", CartPartRecorded: true, Count: 10}, EffectNone, 0},
		{"no style's part, no cart", protocol.StrokeInput{CountSettings: consume, Part: "P", Parts: 3,
			PLCPart: protocol.PLCPartUnplaced}, EffectNone, 0},
		{"another style's part, a cart at the seat", protocol.StrokeInput{CountSettings: consume, Part: "P", Parts: 3,
			PLCPart: protocol.PLCPartOther, CartPresent: true, CartPart: "P", CartPartRecorded: true, Count: 10}, EffectNone, 0},
		{"another style's part, no cart", protocol.StrokeInput{CountSettings: consume, Part: "P", Parts: 3,
			PLCPart: protocol.PLCPartOther}, EffectNone, 0},
		{"its own part, a cart of another part", protocol.StrokeInput{CountSettings: consume, Part: "P", Parts: 3,
			PLCPart: protocol.PLCPartItsCart, CartPresent: true, CartPart: "Q", CartPartRecorded: true, Count: 10}, EffectNone, 0},
		{"the plan's part, a cart at the seat", protocol.StrokeInput{CountSettings: consume, Part: "P", Parts: 3,
			CartPresent: true, CartPart: "P", CartPartRecorded: true, Count: 10}, EffectCart, 3},
		{"the plan's part, no cart", protocol.StrokeInput{CountSettings: consume, Part: "P", Parts: 3}, EffectNoCart, 3},
	} {
		out := protocol.Stroke(c.in)
		if e, n := effectOf(out); e != c.effect || n != c.n {
			t.Errorf("%s: %+v reads as %v of %d, want %v of %d", c.name, out, e, n, c.effect, c.n)
		}
	}
}

// TestPlace_TheRuleIsRunAgainOnlyAtItsOwnVersion: a draw the table charges to
// another cart (row 2), whose stroke of another style's part the Edge's rule
// charged to its cart, as version 1 did; version 2 (K9) sends it to the
// ledger. Recorded under the version Core runs, the rule run again disagrees;
// recorded under the version before, it is not run again (rule_agrees NULL),
// so a change of the rule does not read as the station deciding otherwise.
func TestPlace_TheRuleIsRunAgainOnlyAtItsOwnVersion(t *testing.T) {
	t.Parallel()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "P",
		Parts: 3, PLCPart: protocol.PLCPartOther, CartPresent: true, CartPart: "P", CartPartRecorded: true, Count: 10}
	charged := protocol.StrokeOutcome{Kind: protocol.StrokeCharged, Charge: 3}
	for _, c := range []struct {
		rule int
		want string
	}{{protocol.CountRuleVersion, "false"}, {protocol.CountRuleVersion - 1, "not run"}} {
		d := pendingDraw{id: caseID, kind: KindDraw, role: protocol.ClaimRoleConsume, rule: c.rule, in: in, out: charged}
		j := place(d, Verdict{Row: 2, ChargeTo: 7})
		got := "not run"
		if j.ruleAgrees != nil {
			got = fmt.Sprint(*j.ruleAgrees)
		}
		if got != c.want {
			t.Errorf("a draw recorded under rule %d: the rule run again at Core agrees %s, want %s", c.rule, got, c.want)
		}
	}
}

// TestSettleWait_TheNextCartRowDecides is row 7's wait (settleWait), one case
// per end: the lift (stamp 20, Core's applied row 50 when it lifted) waits on
// the draw at row 100 of seat 3 at node N. The told row with the lift's stamp
// stands whatever its word, which settleWait does not read (Tail has none): a
// lift the seat repair healed is told "repair" (the final-fixes brief's step
// 9; before it, only pickup or retire stood, and the cases named the words).
func TestSettleWait_TheNextCartRowDecides(t *testing.T) {
	t.Parallel()
	lift := leave(20, 7)
	told := func(id int64, node string, st int64) Tail {
		return Tail{ID: id, Kind: KindTold, Node: node, Stamp: st}
	}
	cases := []struct {
		name             string
		tail             []Tail
		settled, standsW bool
	}{
		{"its lift's told row follows (its stamp): stands", []Tail{told(101, "N", 20)}, true, true},
		{"a start row between the lift's applied row and the word: flagged",
			[]Tail{{ID: 60, Kind: protocol.LogKindStart}, told(101, "N", 20)}, true, false},
		{"Core not heard between them: flagged",
			[]Tail{{ID: 105, Kind: KindCoreNotHeard}, told(110, "N", 20)}, true, false},
		{"a start after the word does not count",
			[]Tail{told(101, "N", 20), {ID: 102, Kind: protocol.LogKindStart}}, true, true},
		{"the next cart row carries another stamp: flagged", []Tail{told(101, "N", 21)}, true, false},
		{"a word at another node is not the seat's", []Tail{told(101, "M", 20)}, false, false},
		{"a told row before the draw is not the next one", []Tail{told(90, "N", 5)}, false, false},
		{"the seat deleted first: flagged",
			[]Tail{{ID: 101, Kind: KindSeatDeleted, Seat: 3}, told(102, "N", 20)}, true, false},
		{"another seat deleted: still waiting", []Tail{{ID: 101, Kind: KindSeatDeleted, Seat: 4}}, false, false},
		{"nothing yet: waiting", nil, false, false},
	}
	for _, c := range cases {
		settled, stands := settleWait(lift, caseID, 3, "N", c.tail)
		if settled != c.settled || stands != c.standsW {
			t.Errorf("%s: settled=%t stands=%t, want %t %t", c.name, settled, stands, c.settled, c.standsW)
		}
	}
}

// genDraw is a random draw over a small world, so that every row is reached:
// carts 1 to 3 (0 none), parts P and Q, stamps 1 to 12, applied rows around
// the draw's id 100, eras 1 and 2, and Core's lowest stamp 0 (Core holds a
// placement at 1 elsewhere) or, one draw in five, up to the node's lowest.
func genDraw(r *rand.Rand) DrawFacts {
	d := DrawFacts{Era: 1, ID: 100, Parts: []string{"P"}, Effect: Effect(r.Intn(3)), CatchUp: r.Intn(3) == 0}
	if r.Intn(10) != 0 {
		d.Told = new(int64(r.Intn(13)))
	}
	// A catch-up's told stamp before its stop: none kept, the told stamp
	// itself, or any stamp.
	switch r.Intn(4) {
	case 0:
	case 1:
		d.ToldBefore = d.Told
	default:
		d.ToldBefore = new(int64(r.Intn(13)))
	}
	if d.Effect == EffectCart {
		d.Cart = int64(1 + r.Intn(3))
	} else if r.Intn(2) == 0 {
		d.Cart = int64(r.Intn(4))
	}
	seqs := r.Perm(12)
	n := r.Intn(5)
	slices.Sort(seqs[:n])
	for i := 0; i < n; i++ {
		p := NodePlacement{Seq: int64(seqs[i] + 1), Cart: int64(1 + r.Intn(3)), Part: []string{"P", "Q"}[r.Intn(2)],
			Side: []Side{Arrived, Left, Reseated}[r.Intn(3)], Robot: r.Intn(6) != 0, Recorded: r.Intn(8) != 0,
			Era: int64(1 + r.Intn(2)), Applied: int64(95 + r.Intn(10))}
		// The upgrade's row is an arrival, drawn once at the upgrade: below
		// every later placement's stamp at the node.
		if i == 0 && r.Intn(6) == 0 {
			p.Upgrade, p.Side = true, Arrived
		}
		d.Placements = append(d.Placements, p)
	}
	if r.Intn(5) == 0 {
		lo := int64(12)
		if n > 0 {
			lo = int64(seqs[0] + 1)
		}
		d.LowestStamp = r.Int63n(lo + 1)
	}
	r.Shuffle(len(d.Placements), func(i, j int) { d.Placements[i], d.Placements[j] = d.Placements[j], d.Placements[i] })
	return d
}

// judged reports whether whoseParts reads d's placements: a told stamp at or
// below a placement at the node or Core's lowest stamp (rows 0 and 1 stand
// unjudged, in the table's order).
func judged(d DrawFacts) bool {
	return d.Told != nil && (*d.Told <= d.LowestStamp || *d.Told <= highestAt(d.Placements))
}

// endedBefore reports whether the stay of cart at the node that the draw is
// charged to ended before d: a before-placement that is a leave of cart or
// another cart's arrival, stamped above the stay's start. from is the stay's
// start (row 5's arrival); -1 reads it as cart's last before-arrival, with no
// such arrival any before-leave of cart ending it.
func endedBefore(d DrawFacts, cart, from int64) bool {
	before, _ := d.split(*d.Told)
	if from < 0 {
		for _, p := range before {
			if p.arrives() && p.Cart == cart {
				from = p.Seq
			}
		}
	}
	for _, p := range before {
		if p.Seq <= from {
			continue
		}
		if (p.Side == Left && p.Cart == cart) || (p.arrives() && p.Cart != cart) {
			return true
		}
	}
	return false
}

// stretchArrival is the property test's own reading of a catch-up's stretch:
// the placements at its node stamped above its told stamp before the stop,
// less the upgrade's row, those after the draw (an applied row at or above
// it in its era, stamped above its told stamp) and a reseat of the seat's
// cart stamped above its told stamp. ok when the stretch holds
// exactly one arrival (a reseat of another cart counts), it is an arrival of
// one of the draw's parts that a robot landed, and no leave of its cart
// follows it in the stretch.
func stretchArrival(d DrawFacts) (NodePlacement, bool) {
	if d.ToldBefore == nil {
		return NodePlacement{}, false
	}
	var in []NodePlacement
	for _, p := range d.Placements {
		after := p.Recorded && p.Era == d.Era && d.ID <= p.Applied && p.Seq > *d.Told
		if p.Seq > *d.ToldBefore && !p.Upgrade && !after && !(p.Side == Reseated && p.Cart == d.Cart && p.Seq > *d.Told) {
			in = append(in, p)
		}
	}
	var one NodePlacement
	n := 0
	for _, p := range in {
		if p.Side == Arrived || p.Side == Reseated {
			one, n = p, n+1
		}
	}
	if n != 1 || one.Side != Arrived || !one.Robot || !slices.Contains(d.Parts, one.Part) {
		return NodePlacement{}, false
	}
	for _, p := range in {
		if p.Side == Left && p.Cart == one.Cart && p.Seq > one.Seq {
			return NodePlacement{}, false
		}
	}
	return one, true
}

// TestWhoseParts_Properties holds the table (docs/uop-architecture.md, "Whose
// parts") over 200,000 generated draws (genDraw), one property per rule of it
// that a verdict must keep whatever the draw. Rows 0 and 1 stand
// unjudged before any other row is read, so the properties that speak of a
// judged draw hold over draws whoseParts judges (judged).
func TestWhoseParts_Properties(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(20261210))
	fail := map[string]int{}
	report := func(prop string, d DrawFacts, v Verdict) {
		if fail[prop]++; fail[prop] <= 3 {
			t.Errorf("%s\n  draw %+v (told %s, before %s)\n  verdict %s", prop, d, showStamp(d.Told),
				showStamp(d.ToldBefore), showVerdict(v))
		}
	}
	for i := 0; i < 200_000; i++ {
		d := genDraw(r)
		v := whoseParts(d)
		var u []NodePlacement
		var c int64
		if judged(d) {
			var before []NodePlacement
			before, u = d.split(*d.Told)
			c, _ = cartAfter(before)
		}
		// Row 1 is a told stamp above Core's lowest and every placement at
		// the node (a restored Core's lost stamps), whatever Core holds
		// elsewhere; at or below either, the draw is judged.
		if d.Told != nil && *d.Told > d.LowestStamp && *d.Told > highestAt(d.Placements) && !(v.Row == 1 && v.Stands) {
			report("a draw told above Core's lowest and every placement at its node is not row 1", d, v)
		}
		if d.Told != nil && *d.Told <= highestAt(d.Placements) && v.Row == 1 {
			report("a draw told at or below a placement Core holds at its node is row 1", d, v)
		}
		if d.Told != nil && *d.Told <= d.LowestStamp && v.Row == 1 {
			report("a draw told at or below Core's lowest stamp is row 1", d, v)
		}
		// No draw is charged to a cart whose end of stay is before it.
		if judged(d) {
			if v.Stands && d.Effect == EffectCart && endedBefore(d, d.Cart, -1) {
				report("a draw stands on a cart whose stay ended before it", d, v)
			}
			if v.ChargeTo != 0 && endedBefore(d, v.ChargeTo, v.StaySeq) {
				report("a draw is charged to a cart whose stay ended before it", d, v)
			}
			if v.Waits && endedBefore(d, d.Cart, -1) {
				report("a draw waits on a cart whose stay ended before it", d, v)
			}
		}
		// No draw that charged no cart is flagged, except a "no cart" draw
		// by row 4 or a catch-up by row 2.
		if d.Effect != EffectCart && v.Flagged && !(d.Effect == EffectNoCart && v.Row == 4) && v.Row != 2 {
			report("a draw that charged no cart is flagged", d, v)
		}
		// A "no cart" draw, not a catch-up, at a seat with no cart, with no
		// cart before it and exactly one arrival of its part unordered, is
		// charged to that arrival (row 5; a catch-up is row 2's, below).
		if judged(d) && d.Effect == EffectNoCart && !d.CatchUp && d.Cart == 0 && c == 0 && len(u) == 1 &&
			u[0].Side == Arrived && slices.Contains(d.Parts, u[0].Part) && v.ChargeTo != u[0].Cart {
			report("a no-cart draw with one arrival of its part unordered is not charged to it", d, v)
		}
		// A catch-up at row 2 is charged to the one arrival in its stretch
		// when that arrival takes its part, no person moved it by hand, and
		// it did not leave again in the stretch; any other is flagged and
		// charged to no cart, a catch-up whose Edge kept no told stamp before
		// its stop among them.
		if v.Row == 2 {
			one, ok := stretchArrival(d)
			switch {
			case ok && (v.ChargeTo != one.Cart || v.StaySeq != one.Seq || v.Flagged):
				report("a catch-up with one arrival of its part in its stretch is not charged to it", d, v)
			case !ok && (!v.Flagged || v.ChargeTo != 0):
				report("a catch-up with no one arrival of its part in its stretch is not flagged", d, v)
			}
		}
		// A draw that moved nothing (held, or a wrong part's, which goes to
		// the ledger) is charged to no cart and waits on none.
		if d.Effect == EffectNone && (v.ChargeTo != 0 || v.Waits) {
			report("a draw that moved nothing is charged to a cart or waits on one", d, v)
		}
		// A catch-up draw that charged a cart never stands when a cart word
		// moved the stamp or U is not empty.
		if judged(d) && d.CatchUp && d.Effect == EffectCart && (d.ToldBefore == nil || *d.ToldBefore != *d.Told ||
			len(u) > 0) && (v.Stands || v.Waits) {
			report("a catch-up that charged a cart stands though its seat was told or U is not empty", d, v)
		}
		// Nothing stands except by rows 0, 1, 3, 4 (a draw that charged no
		// cart and was not "no cart"), 6 and 7; row 8 never stands.
		if v.Stands && !(v.Row <= 1 || v.Row == 3 || (v.Row == 4 && d.Effect == EffectNone) || v.Row == 6) {
			report("a draw stands by a row that never stands", d, v)
		}
		if v.Row == 8 && (v.Stands || v.ChargeTo != 0 || v.Waits) {
			report("row 8 stands", d, v)
		}
		// The verdict reads placements by stamp, never by the order listed.
		shuffled := d
		shuffled.Placements = slices.Clone(d.Placements)
		r.Shuffle(len(shuffled.Placements), func(i, j int) {
			shuffled.Placements[i], shuffled.Placements[j] = shuffled.Placements[j], shuffled.Placements[i]
		})
		if w := whoseParts(shuffled); !verdictsEqual(v, w) {
			report("the verdict moved with the order the placements are listed", d, v)
		}
	}
	for prop, n := range fail {
		t.Logf("%s: %d draws", prop, n)
	}
}

// TestSettleWait_Properties holds row 7's wait over generated tails: a
// charge that is not a catch-up, with only its own cart's lift unordered,
// stands when the seat's next told row carries that lift's stamp (whatever
// its word: Tail carries none) with no start or "Core not heard" row between
// the lift's applied row and it, and is flagged otherwise (the stamp alone
// since the final-fixes brief's step 9).
func TestSettleWait_Properties(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(1210))
	kinds := []string{KindTold, KindTold, KindTold, protocol.LogKindStart, KindCoreNotHeard, KindSeatDeleted, "draw"}
	for i := 0; i < 100_000; i++ {
		d := draw(arrival(5, 7, "P"), leave(20, 7))
		v := whoseParts(d)
		if v.Row != 7 || v.Ends == nil {
			t.Fatalf("the fixture is not row 7: %s", showVerdict(v))
		}
		var tail []Tail
		for id := v.Ends.Applied + 1; id <= caseID+12; id++ {
			if id == caseID || r.Intn(3) != 0 {
				continue
			}
			k := kinds[r.Intn(len(kinds))]
			row := Tail{ID: id, Kind: k, Node: []string{"N", "M"}[r.Intn(4)/3], Seat: int64(3 + r.Intn(4)/3)}
			if k == KindTold {
				row.Stamp = []int64{20, 21}[r.Intn(4)/3]
			}
			tail = append(tail, row)
		}
		settled, stands := settleWait(*v.Ends, caseID, 3, "N", tail)
		// The wait's rule, read from the tail directly.
		var next *Tail
		crossed, deleted := false, false
		for j := range tail {
			row := tail[j]
			if row.ID > caseID && row.Kind == KindSeatDeleted && row.Seat == 3 && next == nil {
				deleted = true
				break
			}
			if row.ID > caseID && row.Kind == KindTold && row.Node == "N" {
				next = &tail[j]
				break
			}
		}
		for _, row := range tail {
			if (row.Kind == protocol.LogKindStart || row.Kind == KindCoreNotHeard) && (next == nil || row.ID < next.ID) {
				crossed = true
			}
		}
		switch {
		case deleted && (!settled || stands):
			t.Fatalf("a wait that met its seat's deletion is not flagged: %+v", tail)
		case next == nil && !deleted && settled:
			t.Fatalf("a wait settled with no cart word and no deletion: %+v", tail)
		case next != nil && !settled:
			t.Fatalf("a wait did not settle on its seat's next cart row: %+v", tail)
		case next != nil:
			if want := next.Stamp == 20 && !crossed; stands != want {
				t.Fatalf("next %+v crossed=%t: stands=%t, want %t; tail %+v", *next, crossed, stands, want, tail)
			}
		}
	}
}

// TestUnplacedParts_AFlaggedRowsPartsAreThoseItChargedTheCart: the parts not
// placed a fold counts (FoldCarts, Folded.Flagged) are the parts its flagged
// rows charged the cart on the Edge, read from the row's body as the count
// rule's own outcome: a draw's charge on the cart, and a hold carried onto it,
// its count. None for a draw that logged its parts with no cart while the seat
// held a closed cart or one of another part (row 4 names that cart, which
// nothing charged), a wrong part, a held stroke, a capture, a hold with no
// count, nor a row whose body is not there. Re-based from rows to parts by the
// final-fixes brief's step 3 (a flagged draw of 1,024 lists 1,024).
func TestUnplacedParts_AFlaggedRowsPartsAreThoseItChargedTheCart(t *testing.T) {
	t.Parallel()
	consume := protocol.CountSettings{Role: protocol.ClaimRoleConsume}
	draw := func(in protocol.StrokeInput) []byte {
		raw, err := json.Marshal(map[string]any{"in": in, "out": protocol.Stroke(in)})
		if err != nil {
			t.Fatalf("a draw's body: %v", err)
		}
		return raw
	}
	for _, c := range []struct {
		name string
		kind string
		body []byte
		want int
	}{
		{"a draw that charged the seat's cart", KindDraw, draw(protocol.StrokeInput{CountSettings: consume, Part: "P",
			Parts: 3, CartPresent: true, CartPart: "P", CartPartRecorded: true, Count: 10}), 3},
		{"a draw of 1,024 that charged the seat's cart", KindDraw, draw(protocol.StrokeInput{CountSettings: consume,
			Part: "P", Parts: 1024, CartPresent: true, CartPart: "P", CartPartRecorded: true, Count: 2000}), 1024},
		{"a hold carried onto the cart", KindHoldCarried, []byte(`{"part":"P","parts":6,"count":4}`), 4},
		{"a hold carried with no count", KindHoldCarried, []byte(`{"part":"P","parts":6}`), 0},
		{"no cart: the seat's cart closed", KindDraw, draw(protocol.StrokeInput{CountSettings: consume, Part: "P",
			Parts: 3, CartPresent: true, CartClosed: true, CartPart: "P", CartPartRecorded: true, Count: 10}), 0},
		{"no cart: the seat's cart of another part", KindDraw, draw(protocol.StrokeInput{CountSettings: consume,
			Part: "P", Parts: 3, CartPresent: true, CartPart: "Q", CartPartRecorded: true, Count: 10}), 0},
		{"a wrong part", KindDraw, draw(protocol.StrokeInput{CountSettings: consume, Part: "P", Parts: 3,
			PLCPart: protocol.PLCPartOther, CartPresent: true, CartPart: "P", CartPartRecorded: true, Count: 10}), 0},
		{"a held stroke", KindDraw, draw(protocol.StrokeInput{CountSettings: protocol.CountSettings{
			Role: protocol.ClaimRoleProduce}, Part: "P", Parts: 3, CartComing: true}), 0},
		{"a capture", KindCapture, []byte(`{"parts":3}`), 0},
		{"a draw with no body read", KindDraw, nil, 0},
	} {
		if got := unplacedParts(c.kind, c.body); got != c.want {
			t.Errorf("%s (%s %s): %d parts, want %d", c.name, c.kind, c.body, got, c.want)
		}
	}
}
