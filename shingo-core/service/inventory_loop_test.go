package service

import (
	"reflect"
	"testing"

	"shingo/protocol"
	"shingocore/store/inventory"
	"shingocore/store/loaders"
	"shingocore/store/orders"
	"shingocore/store/stationlog"
)

// binding is a monitored (position, part) as LoopBindings reads it.
func binding(node, payload, layout string, threshold, pack, windows int) inventory.Binding {
	return inventory.Binding{CoreNodeName: node, PayloadCode: payload, Threshold: threshold, LoaderID: 1,
		LoaderName: "L", Layout: layout, PositionNodeID: 9, Pack: pack, Windows: windows, Members: node, CompletedL1: 1}
}

func rowFor(t *testing.T, v LoopView, node string) LoopRow {
	t.Helper()
	for _, r := range v.Rows {
		if r.Node == node {
			return r
		}
	}
	t.Fatalf("no row at %s in %+v", node, v.Rows)
	return LoopRow{}
}

// TestBuildLoopView_ChipsAndBelow pins the chip rule: a one-bin dedicated
// home at a UoP threshold of a pack or more refills when it empties and is not
// read as below threshold; a threshold over what a multi-bin home (a shared
// loader's windows) can hold is above home capacity, not below either; a home
// under a pack with less in the loop is below.
func TestBuildLoopView_ChipsAndBelow(t *testing.T) {
	t.Parallel()
	v := BuildLoopView(LoopInputsRead{
		Bindings: []inventory.Binding{
			binding("SMN_018", "P-FULL", loaders.LayoutDedicatedPositions, 251, 250, 1), // threshold over a pack
			binding("SMN_035", "P-EQ", loaders.LayoutDedicatedPositions, 4500, 4500, 1), // threshold = a pack
			binding("SMN_023", "P-LOW", loaders.LayoutDedicatedPositions, 120, 2000, 1), // under a pack, 100 in loop
			binding("PLK_W1", "P-WIN", loaders.LayoutSharedWindow, 90, 40, 2),           // 90 > 2 x 40
			binding("PLK_X1", "P-OK", loaders.LayoutSharedWindow, 40, 40, 1),            // 40 = 1 x 40: not over
			binding("SMN_099", "P-NOPACK", loaders.LayoutDedicatedPositions, 500, 0, 1), // no pack stated
		},
		Sums: []PayloadSystemUOP{
			{PayloadCode: "P-FULL", TotalUOP: 250}, {PayloadCode: "P-EQ", TotalUOP: 3096},
			{PayloadCode: "P-LOW", TotalUOP: 100}, {PayloadCode: "P-WIN", TotalUOP: 30},
			{PayloadCode: "P-OK", TotalUOP: 10}, {PayloadCode: "P-NOPACK", TotalUOP: 10},
		},
	})
	for node, want := range map[string]string{
		"SMN_018": LoopRefillsWhenEmpty, "SMN_035": LoopRefillsWhenEmpty, "SMN_023": LoopBelow,
		"PLK_W1": LoopAboveHomeCapacity, "PLK_X1": LoopBelow, "SMN_099": LoopBelow,
	} {
		if got := rowFor(t, v, node).State; got != want {
			t.Errorf("%s: state %q, want %q", node, got, want)
		}
	}
	if r := rowFor(t, v, "PLK_W1"); r.HomeBins != 2 || r.HomeCapacity != 80 {
		t.Errorf("shared loader of 2 windows x 40: home %d bins, capacity %d; want 2 and 80", r.HomeBins, r.HomeCapacity)
	}
}

// TestBuildLoopView_TimesAndSuggestion pins what the times and the suggestion
// are made of: cover (time to empty) is in-loop UoP x the cycle from the median
// measured rate, lead time (refill takes) the calculator's four inputs summed
// (L2 transit 0), and the suggestion CalculateThresholds over the same inputs.
func TestBuildLoopView_TimesAndSuggestion(t *testing.T) {
	t.Parallel()
	in := LoopInputsRead{
		Bindings: []inventory.Binding{
			binding("A", "P-CLEAR", loaders.LayoutDedicatedPositions, 100, 500, 1),
			binding("B", "P-MARGIN", loaders.LayoutDedicatedPositions, 100, 500, 1),
			binding("C", "P-SHORT", loaders.LayoutDedicatedPositions, 100, 500, 1),
			binding("D", "P-NORATE", loaders.LayoutDedicatedPositions, 100, 500, 1),
		},
		Sums: []PayloadSystemUOP{
			{PayloadCode: "P-CLEAR", TotalUOP: 200}, {PayloadCode: "P-MARGIN", TotalUOP: 60},
			{PayloadCode: "P-SHORT", TotalUOP: 20}, {PayloadCode: "P-NORATE", TotalUOP: 20},
		},
		Leads: map[string]orders.LeadTimeInputs{
			// lead 60 + 120 + 300 = 480 s; rate 0.1/s -> cycle 10 s.
			"P-CLEAR":  {L1QueueSeconds: 60, L1TransitSeconds: 120, L2LoadSeconds: 300, MarketToCellSeconds: 90, SamplesL1: 3, SamplesRetrieve: 3, RatePerSec: 0.1},
			"P-MARGIN": {L1QueueSeconds: 60, L1TransitSeconds: 120, L2LoadSeconds: 300, RatePerSec: 0.1},
			"P-SHORT":  {L1QueueSeconds: 60, L1TransitSeconds: 120, L2LoadSeconds: 300, RatePerSec: 0.1},
			"P-NORATE": {L1QueueSeconds: 60, L1TransitSeconds: 120, L2LoadSeconds: 300},
		},
	}
	v := BuildLoopView(in)
	clear := rowFor(t, v, "A")
	if clear.CycleSeconds == nil || *clear.CycleSeconds != 10 || clear.CoverSeconds == nil || *clear.CoverSeconds != 2000 ||
		clear.LeadSeconds == nil || *clear.LeadSeconds != 480 {
		t.Fatalf("A: cycle/cover/lead = %v/%v/%v, want 10/2000/480",
			deref(clear.CycleSeconds), deref(clear.CoverSeconds), deref(clear.LeadSeconds))
	}
	for node, want := range map[string]float64{"B": 600, "C": 200} {
		if got := rowFor(t, v, node).CoverSeconds; got == nil || *got != want {
			t.Errorf("%s: cover %v, want %v", node, deref(got), want)
		}
	}
	// ceil(480 / 10 x 1.5) = 72, and LOW: L2 coverage is always 0.
	if clear.Suggested == nil || *clear.Suggested != 72 || clear.Confidence != "LOW" {
		t.Errorf("A: suggestion %v %q, want 72 LOW", clear.Suggested, clear.Confidence)
	}
	norate := rowFor(t, v, "D")
	if norate.CoverSeconds != nil || norate.Suggested != nil || norate.LeadSeconds == nil {
		t.Errorf("D (no measured rate): cover %v, suggestion %v, lead %v; want no cover, no suggestion, the lead time",
			norate.CoverSeconds, norate.Suggested, norate.LeadSeconds)
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// TestBuildLoopView_DoubtOffHomeAndLines pins the doubt line (a bin below zero
// and a bin nobody confirmed are named; the bin filling at a produce seat is
// not: its count climbs from the Edge's ticks until it is released), the bins
// named off their home, the lines a loader row is grouped under, a produce
// line's row (in bin, its cycle from what it made, the station), and that a
// loader's window is a position, never a line.
func TestBuildLoopView_DoubtOffHomeAndLines(t *testing.T) {
	t.Parallel()
	v := BuildLoopView(LoopInputsRead{
		Bindings: []inventory.Binding{binding("SMN_025", "P-OFF", loaders.LayoutDedicatedPositions, 100, 2000, 1)},
		Sums:     []PayloadSystemUOP{{PayloadCode: "P-OFF", TotalUOP: 3248}},
		Bins: []inventory.LoopBin{
			{ID: 1, Label: "B1", Node: "SMN_004", PayloadCode: "P-OFF", UOP: 3248, Confirmed: true},
			{ID: 2, Label: "B2", Node: "ALN_004", PayloadCode: "P-NEG", UOP: -407, Confirmed: true},
			{ID: 3, Label: "B3", Node: "ALN_003", PayloadCode: "P-UNC", UOP: 5, Confirmed: false},
			{ID: 4, Label: "B4", Node: "PLN_001", PayloadCode: "P-FG", UOP: 18, Confirmed: false}, // filling at its produce seat: not doubtful
		},
		Claims: []inventory.LoopClaim{
			{ProcessID: "SNF3", CoreNodeName: "ALN_011", PayloadCode: "P-OFF", Role: loaders.RoleConsume},
			{ProcessID: "SNF2", CoreNodeName: "ALN_012", PayloadCode: "P-OFF", Role: loaders.RoleConsume},
			{ProcessID: "PRESS-1", CoreNodeName: "PLN_001", PayloadCode: "P-FG", Role: loaders.RoleProduce, Pack: 30,
				ReorderPoint: 4, Station: "Press Line"},
			{ProcessID: "LOADERS", CoreNodeName: "PLK_W1", PayloadCode: "P-WIN", Role: loaders.RoleProduce, LoaderMember: true},
		},
		LineRates: map[string]float64{"line|PRESS-1|PLN_001|P-FG|produce": 0.05},
	})
	if len(v.Doubt) != 2 || v.Doubt[0].Label != "B3" || v.Doubt[0].Reason != "unconfirmed" ||
		v.Doubt[1].Label != "B2" || v.Doubt[1].Reason != "below_zero" {
		t.Errorf("doubt = %+v, want B3 unconfirmed (ALN_003) and B2 below_zero (ALN_004); B4 is filling at PLN_001", v.Doubt)
	}
	off := rowFor(t, v, "SMN_025")
	if len(off.OffHome) != 1 || off.OffHome[0].Node != "SMN_004" || off.OffHome[0].Bins != 1 {
		t.Errorf("off home = %+v, want 1 bin at SMN_004", off.OffHome)
	}
	if off.Group != "SNF2, SNF3" {
		t.Errorf("group %q, want SNF2, SNF3", off.Group)
	}
	line := rowFor(t, v, "PLN_001")
	if line.Kind != "line" || line.Role != loaders.RoleProduce || line.InBin == nil || *line.InBin != 18 ||
		line.ReorderPoint != 4 || line.CycleSeconds == nil || *line.CycleSeconds != 20 ||
		line.CoverSeconds == nil || *line.CoverSeconds != 240 || line.Station != "Press Line" {
		t.Errorf("produce line row = %+v, want 18 in the bin, a 20 s cycle, 12 left to fill = 240 s", line)
	}
	for _, r := range v.Rows {
		if r.Node == "PLK_W1" {
			t.Error("a loader window's produce claim is listed as a line")
		}
	}
}

// TestBuildLoopView_TheMarks pins the doubt line's two count marks, banded
// over packs and over marks of 1, 5, 10, 25 and 50% of the pack: a declared
// cart's folded count one part under minus the mark is far below zero, at it
// is not; one part over its pack plus the mark is over its range, at it is
// not; each item names its count, the mark and the pack, and marks its line
// row. The live count is apart from the fold: at 1 it says nothing, so a
// mark alone names the cart. A fold with no declaration, or a part stating
// no pack, is judged by no mark (its live count alone: below zero). Far below
// zero comes before an unconfirmed count, on one item. Every item carries its
// bin's pack, whatever its reason (0 for a part stating none).
func TestBuildLoopView_TheMarks(t *testing.T) {
	t.Parallel()
	for _, pack := range []int{30, 132, 345, 900, 2000} {
		for _, pct := range []float64{1, 5, 10, 25, 50} {
			marks := LoopMarks{FarBelowZeroPct: pct, OverRangePct: pct}
			margin := int(float64(pack) * pct / 100)
			low, high := -margin, pack+margin
			for _, c := range []struct {
				count, uop int
				declared   bool
				pack       int
				want       string
				confirmed  bool
			}{
				{low, 1, true, pack, "", true},
				{low - 1, 1, true, pack, DoubtFarBelowZero, true},
				{low - 1, 1, true, pack, DoubtFarBelowZero, false},
				{high, 1, true, pack, "", true},
				{high + 1, 1, true, pack, DoubtOverRange, true},
				{low - 1, low - 1, false, pack, DoubtBelowZero, true},
				{high + 1, 1, false, pack, "", true},
				{low - 1, low - 1, true, 0, DoubtBelowZero, true},
			} {
				in := LoopInputsRead{
					Bins: []inventory.LoopBin{{ID: 7, Label: "C7", Node: "ALN_003", PayloadCode: "P-M", UOP: c.uop,
						Confirmed: c.confirmed, Pack: c.pack}},
					Folds:  map[int64]stationlog.Folded{7: {Count: c.count, Declared: c.declared}},
					Marks:  marks,
					Claims: []inventory.LoopClaim{{ProcessID: "SNF3", CoreNodeName: "ALN_003", PayloadCode: "P-M", Role: loaders.RoleConsume, Pack: pack}},
				}
				v := BuildLoopView(in)
				got := ""
				if len(v.Doubt) > 1 {
					t.Errorf("pack %d at %v%%, count %d: %d items for one bin, want one: %+v", pack, pct, c.count, len(v.Doubt), v.Doubt)
					continue
				}
				if len(v.Doubt) == 1 {
					got = v.Doubt[0].Reason
					if v.Doubt[0].Pack != c.pack {
						t.Errorf("pack %d at %v%%, count %d: %s item's pack %d, want %d", pack, pct, c.count, got,
							v.Doubt[0].Pack, c.pack)
					}
				}
				if got != c.want {
					t.Errorf("pack %d (stated %d) at %v%%, count %d declared %v: reason %q, want %q (marks %d and %d)",
						pack, c.pack, pct, c.count, c.declared, got, c.want, low, high)
					continue
				}
				if got == DoubtFarBelowZero || got == DoubtOverRange {
					d, mark := v.Doubt[0], low
					if got == DoubtOverRange {
						mark = high
					}
					if d.Count == nil || *d.Count != c.count || d.Mark == nil || *d.Mark != mark || d.Pack != pack {
						t.Errorf("pack %d at %v%%: %s item %+v, want count %d, mark %d, pack %d", pack, pct, got, d, c.count, mark, pack)
					}
				}
				if row := rowFor(t, v, "ALN_003"); row.Look != (got != "") {
					t.Errorf("pack %d at %v%%, count %d: the line row's look is %v with reason %q", pack, pct, c.count, row.Look, got)
				}
			}
		}
	}
}

// TestBuildLoopView_SeatDisagreements pins the doubt line's items for a seat
// whose station holds a cart Core does not hold there: Core holds none there
// (the cart retired, or not), or another cart, named. Each links to the cart
// the station holds and marks the line row where it stands; the part's other
// line row, its cart counted and above its reorder point, stays dark. A seat
// whose station holds no cart where Core holds one (an empty seat) links to
// Core's cart, with its part, and marks that part's line row at the node.
func TestBuildLoopView_SeatDisagreements(t *testing.T) {
	t.Parallel()
	v := BuildLoopView(LoopInputsRead{
		Seats: []stationlog.SeatDisagreement{
			{Station: "st", Node: "ALN_003", Seat: 1, SeatCart: 31, Label: "C31", Part: "P-S", Retired: true},
			{Station: "st", Node: "ALN_004", Seat: 1, SeatCart: 32, Label: "C32", Part: "P-S"},
			{Station: "st", Node: "ALN_005", Seat: 1, SeatCart: 33, Label: "C33", Part: "P-S", Cart: 40, CartLabel: "C40"},
			{Station: "st", Node: "ALN_007", Seat: 1, Cart: 41, CartLabel: "C41", CartPart: "P-E"},
		},
		Bins: []inventory.LoopBin{
			{ID: 50, Label: "C50", Node: "ALN_006", PayloadCode: "P-S", UOP: 80, Confirmed: true, Pack: 100},
			{ID: 41, Label: "C41", Node: "ALN_007", PayloadCode: "P-E", UOP: 80, Confirmed: true, Pack: 100},
		},
		Claims: []inventory.LoopClaim{
			{ProcessID: "SNF3", CoreNodeName: "ALN_003", PayloadCode: "P-S", Role: loaders.RoleConsume},
			{ProcessID: "SNF3", CoreNodeName: "ALN_004", PayloadCode: "P-S", Role: loaders.RoleConsume},
			{ProcessID: "SNF3", CoreNodeName: "ALN_005", PayloadCode: "P-S", Role: loaders.RoleConsume},
			{ProcessID: "SNF3", CoreNodeName: "ALN_006", PayloadCode: "P-S", Role: loaders.RoleConsume, Pack: 100,
				ReorderPoint: 20},
			{ProcessID: "SNF3", CoreNodeName: "ALN_007", PayloadCode: "P-E", Role: loaders.RoleConsume, Pack: 100,
				ReorderPoint: 20},
		},
	})
	want := []DoubtBin{
		{BinID: 31, Label: "C31", Node: "ALN_003", PayloadCode: "P-S", Reason: DoubtRetired},
		{BinID: 32, Label: "C32", Node: "ALN_004", PayloadCode: "P-S", Reason: DoubtNoCartHere},
		{BinID: 33, Label: "C33", Node: "ALN_005", PayloadCode: "P-S", Reason: DoubtAnotherCart, CoreCart: 40, CoreCartLabel: "C40"},
		{BinID: 41, Label: "C41", Node: "ALN_007", PayloadCode: "P-E", Reason: DoubtEmptySeat},
	}
	if !reflect.DeepEqual(v.Doubt, want) {
		t.Errorf("doubt = %+v, want %+v", v.Doubt, want)
	}
	for node, look := range map[string]bool{"ALN_003": true, "ALN_004": true, "ALN_005": true, "ALN_006": false,
		"ALN_007": true} {
		if got := rowFor(t, v, node).Look; got != look {
			t.Errorf("%s: look %v, want %v", node, got, look)
		}
	}
}

// TestBuildLoopView_Lines pins the Lines table's row for each role: one row
// per claim of a running style, consume and produce; time left until the bin
// is empty (consume) or full (produce) at the node's tick rate, absent with no
// rate; past the threshold when a consume bin is at or under its cell reorder
// point, or a produce bin at or over the level its cell decides at
// (protocol.ClaimDemandLevel) or over its pack. No bin or an empty one at a
// consume spot, and a full one at a produce spot, is nothing left whatever
// the rate (a full bin stops the line); no bin at a produce spot is nothing to
// fill.
func TestBuildLoopView_Lines(t *testing.T) {
	t.Parallel()
	rates := map[string]float64{}
	claim := func(node, role string, pack, rp int, rate float64) inventory.LoopClaim {
		c := inventory.LoopClaim{ProcessID: "SNF3", CoreNodeName: node, PayloadCode: "P-" + node, Role: role,
			Pack: pack, ReorderPoint: rp}
		rates[lineKey(c)] = rate
		return c
	}
	bin := func(node string, uop int) inventory.LoopBin {
		return inventory.LoopBin{ID: int64(len(node)), Label: node, Node: node, PayloadCode: "P-" + node, UOP: uop, Confirmed: true}
	}
	v := BuildLoopView(LoopInputsRead{
		Bins: []inventory.LoopBin{
			bin("C-OK", 100), bin("C-AT", 20), bin("C-NORATE", 5), bin("C-EMPTY", 0),
			bin("P-OK", 50), bin("P-EARLY", 120), bin("P-FULL", 132), bin("P-OVER", 140), bin("P-STOPPED", 132),
		},
		Claims: []inventory.LoopClaim{
			claim("C-OK", loaders.RoleConsume, 132, 20, 0.1),     // 100 at 10 s each: 1000 s, over its RP
			claim("C-AT", loaders.RoleConsume, 132, 20, 0.1),     // at its RP: beyond
			claim("C-NORATE", loaders.RoleConsume, 132, 0, 0),    // no rate: no time left; 5 > RP 0
			claim("C-NONE", loaders.RoleConsume, 132, 0, 0.1),    // no bin: nothing left, beyond even at RP 0
			claim("C-EMPTY", loaders.RoleConsume, 132, 0, 0),     // an empty bin, no rate: nothing left
			claim("P-OK", loaders.RoleProduce, 132, 0, 0.1),      // RP 0 decides at the pack: 50 is short of it
			claim("P-EARLY", loaders.RoleProduce, 132, 110, 0.1), // RP 110 under the pack: 120 is past it
			claim("P-FULL", loaders.RoleProduce, 132, 0, 0.1),    // at the pack
			claim("P-OVER", loaders.RoleProduce, 132, 200, 0.1),  // RP over the pack decides at the pack; and over the pack
			claim("P-NONE", loaders.RoleProduce, 132, 0, 0.1),    // no bin: nothing to fill, not beyond
			claim("P-STOPPED", loaders.RoleProduce, 132, 0, 0),   // full, no rate: nothing left
		},
		LineRates: rates,
	})
	for _, c := range []struct {
		node   string
		inBin  any
		cover  any
		beyond bool
	}{
		{"C-OK", 100, 1000.0, false},
		{"C-AT", 20, 200.0, true},
		{"C-NORATE", 5, nil, false},
		{"C-NONE", nil, 0.0, true},
		{"C-EMPTY", 0, 0.0, true},
		{"P-OK", 50, 820.0, false},
		{"P-EARLY", 120, 120.0, true},
		{"P-FULL", 132, 0.0, true},
		{"P-OVER", 140, 0.0, true},
		{"P-NONE", nil, nil, false},
		{"P-STOPPED", 132, 0.0, true},
	} {
		r := rowFor(t, v, c.node)
		var inBin any
		if r.InBin != nil {
			inBin = *r.InBin
		}
		if r.Kind != "line" || inBin != c.inBin || deref(r.CoverSeconds) != c.cover || r.Beyond != c.beyond || r.Look != c.beyond {
			t.Errorf("%s: in bin %v, time left %v, beyond %v, look %v; want %v, %v, %v, %v",
				c.node, inBin, deref(r.CoverSeconds), r.Beyond, r.Look, c.inBin, c.cover, c.beyond, c.beyond)
		}
	}
}

// TestBuildLoopView_LineOnTheWay pins a line's On the way: the live orders not
// yet delivered that set a bin down at its node, by the one spelling
// (protocol.OrderPlacesBinAt). A plain order by its delivery node; a complex
// order by its steps, so a swap's final drop elsewhere still counts at the line
// and a lift that sets nothing down there does not. A consume spot counts fulls
// of its part; a produce spot counts the empties coming whatever they are for.
func TestBuildLoopView_LineOnTheWay(t *testing.T) {
	t.Parallel()
	// A one-robot swap lifts the line's bin, puts it away, fetches the other
	// and sets it down at the line last.
	swapAt := func(node string) string {
		return `[{"action":"pickup","node":"` + node + `"},{"action":"dropoff","node":"SMN_002"},` +
			`{"action":"pickup","node":"SMN_001"},{"action":"dropoff","node":"` + node + `"}]`
	}
	v := BuildLoopView(LoopInputsRead{
		Claims: []inventory.LoopClaim{
			{ProcessID: "SNF3", CoreNodeName: "ALN_011", PayloadCode: "P-IN", Role: loaders.RoleConsume, Pack: 132},
			{ProcessID: "SNF3", CoreNodeName: "ALN_012", PayloadCode: "P-OUT", Role: loaders.RoleProduce, Pack: 2400},
			{ProcessID: "SNF3", CoreNodeName: "ALN_013", PayloadCode: "P-IDLE", Role: loaders.RoleProduce, Pack: 2400},
		},
		Live: []inventory.LiveOrder{
			{OrderType: protocol.OrderTypeRetrieve, DeliveryNode: "ALN_011", PayloadCode: "P-IN"},    // a full: counts
			{OrderType: protocol.OrderTypeRetrieve, DeliveryNode: "ALN_011", PayloadCode: "P-OTHER"}, // another part: not at this row
			{OrderType: protocol.OrderTypeComplex, StepsJSON: swapAt("ALN_011"), DeliveryNode: "SMN_002", PayloadCode: "P-IN"},
			{OrderType: protocol.OrderTypeComplex, StepsJSON: swapAt("ALN_012"), DeliveryNode: "SMN_002", PayloadCode: "P-OUT"},
			{OrderType: protocol.OrderTypeRetrieveEmpty, DeliveryNode: "ALN_012"}, // an empty: counts
			{OrderType: protocol.OrderTypeComplex, PayloadCode: "P-OUT", DeliveryNode: "SMN_002", // the full's release
				StepsJSON: `[{"action":"pickup","node":"ALN_012"},{"action":"dropoff","node":"SMN_002"}]`},
			{OrderType: protocol.OrderTypeComplex, StepsJSON: `not json`, DeliveryNode: "ALN_012"}, // nothing says where
		},
	})
	for node, want := range map[string]int{"ALN_011": 2, "ALN_012": 2, "ALN_013": 0} {
		r := rowFor(t, v, node)
		if r.Coming != want || r.Look != r.Beyond {
			t.Errorf("%s: on the way %d, look %v; want %d", node, r.Coming, r.Look, want)
		}
	}
}

// TestBuildLoopView_ALineRowWithABinOnTheWay pins what a bin on its way does
// to a line row's default view: never puts it there. A consume spot holding a
// bin over its reorder point with a full coming, and a produce spot holding no
// bin with an empty coming, fold. A swap in progress is not a problem: a
// consume spot with no bin of its part and a bin of any part coming to the
// node (binComingAt) is not beyond and folds, its full coming (ALN_011) or the
// next part's (ALN_005, a changeover's gap, On the way 0). With nothing coming
// it is beyond (ALN_008), as is an open changeover's spot where the next
// part's bin stands while the claim names the old part (ALN_007).
func TestBuildLoopView_ALineRowWithABinOnTheWay(t *testing.T) {
	t.Parallel()
	v := BuildLoopView(LoopInputsRead{
		Claims: []inventory.LoopClaim{
			{ProcessID: "SNF3", CoreNodeName: "ALN_003", PayloadCode: "P-IN", Role: loaders.RoleConsume, Pack: 132, ReorderPoint: 20},
			{ProcessID: "SNF2", CoreNodeName: "ALN_010", PayloadCode: "P-OUT", Role: loaders.RoleProduce, Pack: 2400},
			{ProcessID: "SNF3", CoreNodeName: "ALN_011", PayloadCode: "P-GAP", Role: loaders.RoleConsume, Pack: 132, ReorderPoint: 20},
			{ProcessID: "SNF1", CoreNodeName: "ALN_005", PayloadCode: "P-OLD", Role: loaders.RoleConsume, Pack: 132},
			{ProcessID: "SNF1", CoreNodeName: "ALN_008", PayloadCode: "P-ALONE", Role: loaders.RoleConsume, Pack: 132, ReorderPoint: 20},
			{ProcessID: "SNF4", CoreNodeName: "ALN_007", PayloadCode: "P-WAS", Role: loaders.RoleConsume, Pack: 900, ReorderPoint: 100},
		},
		Bins: []inventory.LoopBin{
			{ID: 3, Label: "B3", Node: "ALN_003", PayloadCode: "P-IN", UOP: 90, Confirmed: true},
			{ID: 7, Label: "B7", Node: "ALN_007", PayloadCode: "P-NEXT", UOP: 900, Confirmed: true},
		},
		Live: []inventory.LiveOrder{
			{OrderType: protocol.OrderTypeRetrieve, DeliveryNode: "ALN_003", PayloadCode: "P-IN"},
			{OrderType: protocol.OrderTypeRetrieveEmpty, DeliveryNode: "ALN_010"},
			{OrderType: protocol.OrderTypeRetrieve, DeliveryNode: "ALN_011", PayloadCode: "P-GAP"},
			{OrderType: protocol.OrderTypeComplex, PayloadCode: "P-NEXT", DeliveryNode: "SMN_002",
				StepsJSON: `[{"action":"pickup","node":"ALN_005"},{"action":"dropoff","node":"SMN_002"},` +
					`{"action":"pickup","node":"SMN_001"},{"action":"dropoff","node":"ALN_005"}]`},
		},
	})
	for node, want := range map[string]struct {
		coming       int
		beyond, look bool
	}{
		"ALN_003": {1, false, false}, "ALN_010": {1, false, false}, "ALN_011": {1, false, false},
		"ALN_005": {0, false, false}, "ALN_008": {0, true, true}, "ALN_007": {0, true, true},
	} {
		if r := rowFor(t, v, node); r.Coming != want.coming || r.Beyond != want.beyond || r.Look != want.look {
			t.Errorf("%s: on the way %d, beyond %v, look %v; want %d, %v, %v", node, r.Coming, r.Beyond, r.Look,
				want.coming, want.beyond, want.look)
		}
	}
}

// TestBuildLoopView_PartsWithNoCart pins the Lines table's arm for a seat
// left behind: no bin of the part at the seat, nothing on the way, and parts
// its station logged there with no cart since its last cart word read for the
// node. The row shows those parts and needs a look, at 1, 5, 10, 25 and 50
// parts alike (no floor), consume or produce. A swap's gap, its order on the
// way, reads nothing, and shows only when beyond; so does a changeover's gap,
// its order bringing the next part (a plain order or a swap's steps), though
// its On the way stays 0. A bin of the part at the seat reads nothing.
func TestBuildLoopView_PartsWithNoCart(t *testing.T) {
	t.Parallel()
	claims := []inventory.LoopClaim{
		{ProcessID: "SNF2", CoreNodeName: "ALN_010", PayloadCode: "P-OUT", Role: loaders.RoleProduce, Pack: 2400},
		{ProcessID: "SNF3", CoreNodeName: "ALN_003", PayloadCode: "P-IN", Role: loaders.RoleConsume, Pack: 132, ReorderPoint: 20},
		{ProcessID: "SNF3", CoreNodeName: "ALN_011", PayloadCode: "P-GAP", Role: loaders.RoleConsume, Pack: 132},
		{ProcessID: "SNF4", CoreNodeName: "ALN_006", PayloadCode: "P-OUTGAP", Role: loaders.RoleProduce, Pack: 2400},
		{ProcessID: "SNF4", CoreNodeName: "ALN_007", PayloadCode: "P-HERE", Role: loaders.RoleProduce, Pack: 2400},
		{ProcessID: "SNF1", CoreNodeName: "ALN_005", PayloadCode: "P-OLD", Role: loaders.RoleConsume, Pack: 132},
		{ProcessID: "SNF1", CoreNodeName: "ALN_008", PayloadCode: "P-OLD", Role: loaders.RoleConsume, Pack: 132},
	}
	live := []inventory.LiveOrder{
		{OrderType: protocol.OrderTypeRetrieve, DeliveryNode: "ALN_011", PayloadCode: "P-GAP"},
		{OrderType: protocol.OrderTypeRetrieveEmpty, DeliveryNode: "ALN_006"},
		{OrderType: protocol.OrderTypeRetrieve, DeliveryNode: "ALN_005", PayloadCode: "P-NEXT"},
		{OrderType: protocol.OrderTypeComplex, PayloadCode: "P-NEXT", DeliveryNode: "SMN_002",
			StepsJSON: `[{"action":"pickup","node":"SMN_001"},{"action":"dropoff","node":"ALN_008"}]`},
	}
	bins := []inventory.LoopBin{{ID: 7, Label: "B7", Node: "ALN_007", PayloadCode: "P-HERE", UOP: 40, Confirmed: true}}
	for _, parts := range []int{1, 5, 10, 25, 50} {
		noCart := map[string]int{"ALN_010": parts, "ALN_003": parts, "ALN_011": parts, "ALN_006": parts, "ALN_007": parts,
			"ALN_005": parts, "ALN_008": parts}
		v := BuildLoopView(LoopInputsRead{Claims: claims, Live: live, Bins: bins, NoCart: noCart})
		for node, want := range map[string]int{"ALN_010": parts, "ALN_003": parts, "ALN_011": 0, "ALN_006": 0, "ALN_007": 0,
			"ALN_005": 0, "ALN_008": 0} {
			r := rowFor(t, v, node)
			if r.NoCart != want || r.Look != (want > 0 || r.Beyond) {
				t.Errorf("%d parts read at %s: the row shows %d with no cart, look %v (on the way %d); want %d",
					parts, node, r.NoCart, r.Look, r.Coming, want)
			}
		}
		if r := rowFor(t, v, "ALN_010"); !r.Look {
			t.Errorf("%d parts at a produce seat left behind: folded", parts)
		}
		for _, node := range []string{"ALN_005", "ALN_008"} {
			if r := rowFor(t, v, node); r.Coming != 0 {
				t.Errorf("%s: a changeover's order for the next part is on the way %d for the old part; want 0", node, r.Coming)
			}
		}
	}
	if r := rowFor(t, BuildLoopView(LoopInputsRead{Claims: claims}), "ALN_010"); r.NoCart != 0 || r.Look {
		t.Errorf("nothing read at ALN_010: %d with no cart, look %v; want 0, folded", r.NoCart, r.Look)
	}
}

// TestBuildLoopView_LookRule pins the default view: a position shows when its
// in-loop UoP is at or under its UoP threshold (a home that refills when it
// empties: when that home is empty), its threshold is above home capacity, its
// part's count is in doubt, or a bin is on the way; a line when it is past its
// threshold or the bin at it is in doubt. Everything else folds. The second plant is the one where nothing qualifies, so the page
// shows "All N positions healthy" and never an empty table.
func TestBuildLoopView_LookRule(t *testing.T) {
	t.Parallel()
	coming := binding("SMN_004", "P-COMING", loaders.LayoutDedicatedPositions, 100, 500, 1)
	coming.Coming = 1
	v := BuildLoopView(LoopInputsRead{
		Bindings: []inventory.Binding{
			binding("SMN_001", "P-AT", loaders.LayoutDedicatedPositions, 100, 500, 1),      // 100 <= 100
			binding("SMN_002", "P-HEALTHY", loaders.LayoutDedicatedPositions, 100, 500, 1), // 400 > 100
			binding("PLK_W1", "P-CAP", loaders.LayoutSharedWindow, 90, 40, 2),              // above home capacity
			binding("SMN_003", "P-DOUBT", loaders.LayoutDedicatedPositions, 100, 500, 1),   // a bin below zero
			coming,
		},
		Sums: []PayloadSystemUOP{
			{PayloadCode: "P-AT", TotalUOP: 100}, {PayloadCode: "P-HEALTHY", TotalUOP: 400},
			{PayloadCode: "P-CAP", TotalUOP: 200}, {PayloadCode: "P-DOUBT", TotalUOP: 400},
			{PayloadCode: "P-COMING", TotalUOP: 400},
		},
		Bins: []inventory.LoopBin{
			{ID: 1, Label: "B1", Node: "ALN_009", PayloadCode: "P-DOUBT", UOP: -3, Confirmed: true},
			{ID: 2, Label: "B2", Node: "ALN_010", PayloadCode: "P-LDOUBT", UOP: 60, Confirmed: false},
			{ID: 3, Label: "B3", Node: "ALN_011", PayloadCode: "P-LOK", UOP: 60, Confirmed: true},
		},
		Claims: []inventory.LoopClaim{
			{ProcessID: "SNF2", CoreNodeName: "ALN_010", PayloadCode: "P-LDOUBT", Role: loaders.RoleConsume, Pack: 132, ReorderPoint: 20},
			{ProcessID: "SNF3", CoreNodeName: "ALN_011", PayloadCode: "P-LOK", Role: loaders.RoleConsume, Pack: 132, ReorderPoint: 20},
		},
	})
	for node, want := range map[string]bool{
		"SMN_001": true, "SMN_002": false, "PLK_W1": true, "SMN_003": true, "SMN_004": true,
		"ALN_010": true, "ALN_011": false,
	} {
		if got := rowFor(t, v, node).Look; got != want {
			t.Errorf("%s: look %v, want %v", node, got, want)
		}
	}
	if r := rowFor(t, v, "SMN_001"); !r.Beyond {
		t.Error("SMN_001 at its threshold is not beyond it")
	}

	// A home that refills when it empties (one bin, a threshold of a pack or
	// more) shows when its home is empty, not when in-loop sits at or under its
	// threshold, which it does whenever its one bin is all the part has.
	refill := BuildLoopView(LoopInputsRead{
		Bindings: []inventory.Binding{
			binding("SMN_018", "P-HOME", loaders.LayoutDedicatedPositions, 251, 250, 1),   // its bin at home
			binding("SMN_033", "P-AWAY", loaders.LayoutDedicatedPositions, 251, 250, 1),   // its bin at the line
			binding("SMN_026", "P-ZERO", loaders.LayoutDedicatedPositions, 421, 420, 1),   // a bin at home at 0
			binding("SMN_035", "P-NONE", loaders.LayoutDedicatedPositions, 4500, 4500, 1), // no bin anywhere
		},
		Sums: []PayloadSystemUOP{
			{PayloadCode: "P-HOME", TotalUOP: 250}, {PayloadCode: "P-AWAY", TotalUOP: 250},
			{PayloadCode: "P-ZERO", TotalUOP: 0}, {PayloadCode: "P-NONE", TotalUOP: 0},
		},
		Bins: []inventory.LoopBin{
			{ID: 5, Label: "B5", Node: "SMN_018", PayloadCode: "P-HOME", UOP: 250, Confirmed: true},
			{ID: 6, Label: "B6", Node: "ALN_011", PayloadCode: "P-AWAY", UOP: 250, Confirmed: true},
			{ID: 7, Label: "B7", Node: "SMN_026", PayloadCode: "P-ZERO", UOP: 0, Confirmed: true},
		},
	})
	for node, want := range map[string]bool{"SMN_018": false, "SMN_033": true, "SMN_026": true, "SMN_035": true} {
		r := rowFor(t, refill, node)
		if r.State != LoopRefillsWhenEmpty || r.Beyond != want || r.Look != want {
			t.Errorf("%s (refills when empty): state %q, beyond %v, look %v; want beyond and look %v", node, r.State, r.Beyond, r.Look, want)
		}
	}

	healthy := BuildLoopView(LoopInputsRead{
		Bindings: []inventory.Binding{
			binding("SMN_010", "P-A", loaders.LayoutDedicatedPositions, 100, 500, 1),
			binding("SMN_011", "P-B", loaders.LayoutDedicatedPositions, 50, 500, 1),
		},
		Sums: []PayloadSystemUOP{{PayloadCode: "P-A", TotalUOP: 101}, {PayloadCode: "P-B", TotalUOP: 499}},
		Bins: []inventory.LoopBin{{ID: 4, Label: "B4", Node: "ALN_020", PayloadCode: "P-C", UOP: 90, Confirmed: true}},
		Claims: []inventory.LoopClaim{
			{ProcessID: "SNF4", CoreNodeName: "ALN_020", PayloadCode: "P-C", Role: loaders.RoleConsume, Pack: 132, ReorderPoint: 20},
		},
	})
	for _, r := range healthy.Rows {
		if r.Look || r.Beyond {
			t.Errorf("nothing qualifies, yet %s needs a look (beyond %v)", r.Node, r.Beyond)
		}
	}
	if len(healthy.Rows) != 3 {
		t.Errorf("rows = %d, want 3: a healthy row folds, it is not dropped", len(healthy.Rows))
	}
}

// TestBuildLoopView_SuggestionNeedsACompletedL1 pins that a row carries the
// calculator's suggestion only once the position has a completed threshold L1
// cycle in the window.
//
// Scar: the suggestion appeared whenever a part had a measured rate and a
// lead time: at Springfield one order queued and dispatched, never completed,
// gave a 0.023 s lead and a suggestion of 1.
func TestBuildLoopView_SuggestionNeedsACompletedL1(t *testing.T) {
	t.Parallel()
	none := binding("SMN_020", "P-NOCYCLE", loaders.LayoutDedicatedPositions, 100, 500, 1)
	none.CompletedL1 = 0
	one := binding("SMN_021", "P-NOCYCLE", loaders.LayoutDedicatedPositions, 100, 500, 1)
	v := BuildLoopView(LoopInputsRead{
		Bindings: []inventory.Binding{none, one},
		Sums:     []PayloadSystemUOP{{PayloadCode: "P-NOCYCLE", TotalUOP: 50}},
		Leads: map[string]orders.LeadTimeInputs{
			"P-NOCYCLE": {L1QueueSeconds: 0.023, SamplesL1: 0, RatePerSec: 0.1},
		},
	})
	if r := rowFor(t, v, "SMN_020"); r.Suggested != nil || r.Confidence != "" || r.CompletedL1 != 0 {
		t.Errorf("0 completed L1 cycles: suggestion %v %q; want none", r.Suggested, r.Confidence)
	}
	r := rowFor(t, v, "SMN_021")
	if r.Suggested == nil || r.CompletedL1 != 1 {
		t.Fatalf("1 completed L1 cycle at the position: no suggestion")
	}
	t.Logf("PIN inventory-2/suggestion-one-l1 suggested=%d", *r.Suggested)
}

// TestBuildLoopView_TwoCountsThatDiffer pins the doubt line's item for a bin
// whose stored count is not its fold: an item of its own with both numbers,
// the stored one as the bin's count, with the pack of a bin the loop holds and
// none for one it does not, beside any other reason the bin has; it marks the
// line row where the bin stands. With none, nothing is listed.
func TestBuildLoopView_TwoCountsThatDiffer(t *testing.T) {
	t.Parallel()
	in := LoopInputsRead{
		Bins: []inventory.LoopBin{
			{ID: 71, Label: "C71", Node: "ALN_071", PayloadCode: "P-APT", UOP: 480, Confirmed: true, Pack: 600},
			{ID: 72, Label: "C72", Node: "ALN_072", PayloadCode: "P-APT", UOP: -3, Confirmed: true, Pack: 600},
		},
		Folds: map[int64]stationlog.Folded{71: {Count: 500, Declared: true}, 72: {Count: 0, Declared: true}},
		Marks: LoopMarks{FarBelowZeroPct: 20, OverRangePct: 20},
		Claims: []inventory.LoopClaim{{ProcessID: "SNF3", CoreNodeName: "ALN_071", PayloadCode: "P-APT",
			Role: loaders.RoleConsume, Pack: 600, ReorderPoint: 20}},
	}
	if v := BuildLoopView(in); len(v.Doubt) != 1 || v.Doubt[0].Reason != DoubtBelowZero || rowFor(t, v, "ALN_071").Look {
		t.Fatalf("no two counts differ: doubt = %+v, want C72 below zero only", v.Doubt)
	}
	in.Apart = []stationlog.CountApart{
		{ID: 71, Label: "C71", Node: "ALN_071", PayloadCode: "P-APT", Stored: 480, Folded: 500},
		{ID: 72, Label: "C72", Node: "ALN_072", PayloadCode: "P-APT", Stored: -3, Folded: 0},
		{ID: 73, Label: "C73", Node: "SMN_073", Stored: 3, Folded: 0},
	}
	v := BuildLoopView(in)
	fold, none := 500, 0
	want := []DoubtBin{
		{BinID: 71, Label: "C71", Node: "ALN_071", PayloadCode: "P-APT", UOP: 480, Pack: 600, Reason: DoubtCountsApart, Count: &fold},
		{BinID: 72, Label: "C72", Node: "ALN_072", PayloadCode: "P-APT", UOP: -3, Pack: 600, Reason: DoubtBelowZero},
		{BinID: 72, Label: "C72", Node: "ALN_072", PayloadCode: "P-APT", UOP: -3, Pack: 600, Reason: DoubtCountsApart, Count: &none},
		{BinID: 73, Label: "C73", Node: "SMN_073", UOP: 3, Reason: DoubtCountsApart, Count: &none},
	}
	if !reflect.DeepEqual(v.Doubt, want) {
		t.Errorf("doubt = %+v, want %+v", v.Doubt, want)
	}
	if !rowFor(t, v, "ALN_071").Look {
		t.Error("the line row where C71 stands is not marked")
	}
}

// TestBuildLoopView_StrokesNotPlaced pins the doubt line's item for a bin a
// station charged parts Core placed on no cart since its latest count (its
// fold's Flagged): an item of its own naming how many, with the bin's pack,
// beside any other reason the bin has (here below zero, so the bin is named
// twice); it marks the line row where the bin stands and its part's loader
// row. A bin whose fold holds none, declared and drawn on, is named for
// nothing, and its rows stay dark. Parts drawn at the bin's seat on another
// bin (SeatParts) join its own in the one item: 3 and 12 read 15, and 12 with
// none of its own 12; a seat's parts on a bin the loop does not hold list
// nothing.
func TestBuildLoopView_StrokesNotPlaced(t *testing.T) {
	t.Parallel()
	v := BuildLoopView(LoopInputsRead{
		Bindings: []inventory.Binding{
			binding("SMN_041", "P-UNP", loaders.LayoutDedicatedPositions, 100, 500, 1),
			binding("SMN_042", "P-OK", loaders.LayoutDedicatedPositions, 100, 500, 1),
		},
		Sums: []PayloadSystemUOP{{PayloadCode: "P-UNP", TotalUOP: 400}, {PayloadCode: "P-OK", TotalUOP: 400}},
		Bins: []inventory.LoopBin{
			{ID: 61, Label: "C61", Node: "ALN_061", PayloadCode: "P-UNP", UOP: 40, Confirmed: true, Pack: 132},
			{ID: 62, Label: "C62", Node: "SMN_062", PayloadCode: "P-UNP", UOP: -2, Confirmed: true, Pack: 132},
			{ID: 63, Label: "C63", Node: "ALN_063", PayloadCode: "P-OK", UOP: 40, Confirmed: true, Pack: 132},
			{ID: 64, Label: "C64", Node: "ALN_064", PayloadCode: "P-UNP", UOP: 40, Confirmed: true, Pack: 132},
			{ID: 65, Label: "C65", Node: "ALN_065", PayloadCode: "P-UNP", UOP: 40, Confirmed: true, Pack: 132},
		},
		Folds: map[int64]stationlog.Folded{
			61: {Count: 40, Declared: true, Rows: 2, Flagged: 19},
			62: {Count: -2, Declared: true, Rows: 1, Flagged: 1},
			63: {Count: 40, Declared: true, Rows: 9},
			64: {Count: 40, Declared: true, Rows: 9, Flagged: 3},
			65: {Count: 40, Declared: true, Rows: 9},
		},
		SeatParts: map[int64]int{64: 12, 65: 12, 99: 12},
		Marks:     LoopMarks{FarBelowZeroPct: 20, OverRangePct: 20},
		Claims: []inventory.LoopClaim{
			{ProcessID: "SNF3", CoreNodeName: "ALN_061", PayloadCode: "P-UNP", Role: loaders.RoleConsume, Pack: 132,
				ReorderPoint: 20},
			{ProcessID: "SNF3", CoreNodeName: "ALN_063", PayloadCode: "P-OK", Role: loaders.RoleConsume, Pack: 132,
				ReorderPoint: 20},
		},
	})
	want := []DoubtBin{
		{BinID: 61, Label: "C61", Node: "ALN_061", PayloadCode: "P-UNP", UOP: 40, Pack: 132, Reason: DoubtUnplaced,
			Parts: 19},
		{BinID: 64, Label: "C64", Node: "ALN_064", PayloadCode: "P-UNP", UOP: 40, Pack: 132, Reason: DoubtUnplaced,
			Parts: 15},
		{BinID: 65, Label: "C65", Node: "ALN_065", PayloadCode: "P-UNP", UOP: 40, Pack: 132, Reason: DoubtUnplaced,
			Parts: 12},
		{BinID: 62, Label: "C62", Node: "SMN_062", PayloadCode: "P-UNP", UOP: -2, Pack: 132, Reason: DoubtBelowZero},
		{BinID: 62, Label: "C62", Node: "SMN_062", PayloadCode: "P-UNP", UOP: -2, Pack: 132, Reason: DoubtUnplaced,
			Parts: 1},
	}
	if !reflect.DeepEqual(v.Doubt, want) {
		t.Errorf("doubt = %+v, want %+v", v.Doubt, want)
	}
	for node, look := range map[string]bool{"ALN_061": true, "SMN_041": true, "ALN_063": false, "SMN_042": false} {
		if got := rowFor(t, v, node).Look; got != look {
			t.Errorf("%s: look %v, want %v", node, got, look)
		}
	}
}
