package main

import (
	"path/filepath"
	"testing"

	"shingocore/plantspec"
)

// The master's [window] line (on EDGE 2) and its [4x2] cell: their demand
// thresholds against the stock their own cells hold, and the window line's
// loop on its own carriers. It reads plants/master.yaml itself, as
// seed_demo_mg2_test.go does: the shipped file is the thing under test.

// TestEdge2Fixture_ThresholdCoversSeatStock: each section's demand thresholds
// exceed the stock its cells hold. Core's threshold monitor compares a
// threshold with the plant-wide total, cells included, so a threshold the
// cells alone meet freezes above it once the market is drawn down and the
// loader never refires. The seats counted are every consume claim of each
// style a process can change over to (an A/B pair's both halves), not only
// the active style's: PART-X is claimed only by L2-B. A threshold of 0 is
// informational (no loader push) and is skipped.
//
// Scar: Edge2's PART-W ran a threshold of 20 against three cells of 20, and
// a stranded swap waited for a delivery nothing was coming to make.
func TestEdge2Fixture_ThresholdCoversSeatStock(t *testing.T) {
	t.Parallel()
	for name, procs := range map[string][]string{"window": windowLine, "4x2": cell4x2} {
		p := sectionOf(t, procs...)
		if len(p.Demands) == 0 {
			t.Fatalf("[%s] has no demands: its loaders are not in the file", name)
		}
		thresholdsCoverSeats(t, p)
	}
}

func thresholdsCoverSeats(t *testing.T, p *plantspec.Plant) {
	t.Helper()

	processOf := map[string]string{}
	for _, s := range p.Styles {
		processOf[s.Name] = s.Process
	}
	type styleSeat struct{ style, payload string }
	byStyle := map[styleSeat]int64{}
	for _, c := range p.Claims {
		if c.Role == "consume" {
			byStyle[styleSeat{c.Style, c.Payload}] += c.UOPCapacity
		}
	}
	type processSeat struct{ process, payload string }
	most := map[processSeat]int64{}
	for k, n := range byStyle {
		ps := processSeat{processOf[k.style], k.payload}
		most[ps] = max(most[ps], n)
	}
	seatStock := map[string]int64{}
	for k, n := range most {
		seatStock[k.payload] += n
	}

	for _, d := range p.Demands {
		if d.ReplenishUOPThreshold == nil || *d.ReplenishUOPThreshold == 0 {
			continue
		}
		th := int64(*d.ReplenishUOPThreshold)
		if th <= seatStock[d.Payload] {
			t.Errorf("demand %s at %s: threshold %d is not above the %d its cells hold under the style claiming most of it; "+
				"the cells alone meet it and the loader never refires",
				d.Payload, d.Node, th, seatStock[d.Payload])
		}
	}
}

// TestEdge2Fixture_LineTwoCarriesItsOwnCarrierType: line 2's loop is closed
// only if no other plant on the same Core draws its carriers. Core's empties
// keeper sources plant-wide by carrier type, by design, so with both plants'
// carrier named STANDARD line 1's press-empties keeper took line 2's empty.
func TestEdge2Fixture_LineTwoCarriesItsOwnCarrierType(t *testing.T) {
	t.Parallel()
	load := func(name string) *plantspec.Plant {
		t.Helper()
		p, err := plantspec.Load(filepath.Join("..", "..", "..", "plants", name))
		if err != nil {
			t.Fatalf("load plants/%s: %v", name, err)
		}
		return p
	}
	p := load("master.yaml")
	typesOf := func(view *plantspec.Plant) map[string]bool {
		carrier := map[string]string{}
		for _, pl := range p.Payloads {
			carrier[pl.Code] = pl.BinType
		}
		out := map[string]bool{}
		for _, c := range view.Claims {
			if bt := carrier[c.Payload]; bt != "" {
				out[bt] = true
			}
		}
		return out
	}
	one, two := typesOf(p.ForEdge(p.Station())), typesOf(p.ForEdge("edge2.line1"))
	if len(two) == 0 {
		t.Fatal("EDGE 2 runs no claim: the [window] line is not on it")
	}
	for bt := range two {
		if one[bt] {
			t.Errorf("line 2's carrier type %q is also EDGE 1's: on one Core the two lines' carriers are one pool", bt)
		}
	}
}

// TestEdge2Fixture_ProduceClaimsAskAhead: a produce claim with no reorder
// point asks only at full, and the line then waits out its empty's whole
// delivery leg with the bin full, every bin. Every produce claim of the
// fixture that is not a loader sets a reorder point below its capacity, so the
// empty is staged before the bin is full.
func TestEdge2Fixture_ProduceClaimsAskAhead(t *testing.T) {
	t.Parallel()
	p := sectionOf(t, windowLine...)
	capacity := map[string]int64{}
	for _, pl := range p.Payloads {
		capacity[pl.Code] = pl.UOPCapacity
	}
	for _, c := range p.Claims {
		if c.Role != "produce" || c.IsLoader() {
			continue
		}
		limit := c.UOPCapacity
		if limit == 0 {
			limit = capacity[c.Payload]
		}
		if c.ReorderPoint <= 0 || c.ReorderPoint >= limit {
			t.Errorf("produce claim %s/%s: reorder point %d against capacity %d; want one below capacity, so its empty is asked for ahead",
				c.CoreNode, c.Style, c.ReorderPoint, limit)
		}
	}
}

// sectionOf is the master narrowed to some processes: their styles and claims, and
// the demands on the loaders those claims name. The [demo] loop's thresholds are
// sized as about two carts of the market, not by the cells' stock, so the rule
// below is the sections' that were sized by it.
func sectionOf(t *testing.T, procs ...string) *plantspec.Plant {
	t.Helper()
	p := kanbanPressPlant(t)
	in := map[string]bool{}
	for _, pr := range procs {
		in[pr] = true
	}
	out := *p
	out.Styles, out.Claims, out.Demands = nil, nil, nil
	styles := map[string]bool{}
	for _, st := range p.Styles {
		if in[st.Process] {
			styles[st.Name] = true
			out.Styles = append(out.Styles, st)
		}
	}
	nodes := map[string]bool{}
	for _, c := range p.Claims {
		if styles[c.Style] {
			out.Claims = append(out.Claims, c)
			nodes[c.CoreNode] = true
		}
	}
	for _, d := range p.Demands {
		if nodes[d.Node] {
			out.Demands = append(out.Demands, d)
		}
	}
	return &out
}

var (
	windowLine = []string{"LINE-2", "SMN-10-W", "SMN-10-X", "DRAIN-10"}
	cell4x2    = []string{"WELD-6", "LOADER-COMMON-1", "LOADER-COMMON-2", "LOADER-COMMON-3", "LOADER-MIRROR-L", "LOADER-MIRROR-R"}
)
