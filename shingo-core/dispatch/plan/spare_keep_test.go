package plan

import (
	"testing"

	"shingo/protocol"
)

// TestKeepSpot is the kept spot's decision, a row per thing that can stand
// there or still be on its way. A wrong bin a queued swap waits to set down
// behind goes home, and a spot nothing will fill is never left without a word.
// The sentence that needs a person, and no other, ends as the station looks for.
// MUTATION: hold a refill back for a queued order (KeepSpot's bare spot); the spot
// stays bare under a swap whose stock does not come.
// MUTATION: treat a queued order as a sent one in standing; the wrong bin stays
// under the swap that waits for it to go.
func TestKeepSpot(t *testing.T) {
	t.Parallel()
	right := &SpotBin{Label: "B1", Right: true, Held: true}
	wrong := func(held, failed bool) *SpotBin { return &SpotBin{Label: "B1", Held: held, Failed: failed} }
	for _, c := range []struct {
		name   string
		bin    *SpotBin
		orders []SpotOrder
		idle   bool // no bin may be brought
		act    SpotAct
		say    string
		person bool // the sentence needs a person
	}{
		{name: "bare", act: SpotBring},
		{name: "bare, nothing to be brought", idle: true},
		{name: "bare, nothing to be brought, a bin still coming", idle: true,
			orders: []SpotOrder{{Sent: true, Brings: true, SetsDown: true}}, say: "An order is still bringing a bin to SPOT."},
		{name: "bare, the refill on its way", orders: []SpotOrder{{Sent: true, Brings: true, SetsDown: true}}},
		{name: "bare, the refill queued", orders: []SpotOrder{{Brings: true, SetsDown: true}}},
		{name: "bare, a robot on its way to set down there", orders: []SpotOrder{{Sent: true, SetsDown: true}},
			say: "An order is still bringing a bin to SPOT."},
		{name: "bare, a robot that is to hold its bin there", orders: []SpotOrder{{Sent: true, Holds: true}},
			say: "A robot waits at SPOT with a bin, or is on its way there."},
		{name: "bare, a robot on its way to lift there", orders: []SpotOrder{{Sent: true}},
			say: "A robot is still on its way to SPOT."},
		{name: "bare, a queued swap to set down there", orders: []SpotOrder{{SetsDown: true}}, act: SpotBring},
		{name: "bare, a queued trip that is to hold its bin there", orders: []SpotOrder{{Holds: true}}, act: SpotBring},
		{name: "the right bin", bin: right},
		{name: "the right bin, its swap about to lift it", bin: right, orders: []SpotOrder{{Sent: true, Takes: true}}},
		{name: "the right bin, carried off elsewhere", bin: right,
			orders: []SpotOrder{{Takes: true, Away: true}}, say: "An order is taking bin B1 off SPOT."},
		{name: "a wrong bin", bin: wrong(false, false), act: SpotTakeHome},
		{name: "a wrong bin, nothing to be brought", bin: wrong(false, false), idle: true, act: SpotTakeHome},
		{name: "a wrong bin, a queued swap to set down there", bin: wrong(false, false), orders: []SpotOrder{{SetsDown: true}},
			act: SpotTakeHome},
		{name: "a wrong bin, a robot on its way to set down there", bin: wrong(false, false),
			orders: []SpotOrder{{Sent: true, SetsDown: true}}, say: "An order is still bringing a bin to SPOT."},
		{name: "a wrong bin, its take-home under way", bin: wrong(true, false),
			orders: []SpotOrder{{Takes: true, Away: true}}, say: "An order is taking bin B1 off SPOT."},
		{name: "a wrong bin another order holds", bin: wrong(true, false), say: "An order holds bin B1 on SPOT."},
		{name: "a wrong bin whose take-home failed", bin: wrong(false, true),
			say: "Bin B1 was not taken off SPOT. Move it by hand.", person: true},
	} {
		act, say := KeepSpot(SpotFacts{Spot: "SPOT", Fill: !c.idle, Bin: c.bin, Orders: c.orders})
		if act != c.act || say != c.say {
			t.Errorf("%s: act %d %q, want %d %q", c.name, act, say, c.act, c.say)
		}
		if _, got := protocol.ReadStuckBin(say); got != c.person {
			t.Errorf("%s: %q reads as needing a person: %v, want %v", c.name, say, got, c.person)
		}
	}
}
