// S6, the mixed cell: three positions on the load station's counter, two on
// the cell counter.
//
//go:build docker

package scenarios

import (
	"testing"

	"shingo/protocol"
)

// TestCatid4x2_S6_MixedCell: a changeover RUN -> ALT runs through both
// counting paths (a common and a mirror position on each), and then the
// program jumps to a part no style pins. Every position's draws equal the
// parts counted at its own counter; the unmapped part's draw is left on no
// cart per position at the station's positions, and whole in the seat-0 draw
// rows for the cell counter's, which the station strokes never write.
func TestCatid4x2_S6_MixedCell(t *testing.T) {
	t.Parallel()
	c := newW6Cell(t, w6Opts{station: []int{0, 1, 3}})
	c.cycle(12)
	after := c.startChangeover(c.alt)
	c.change(catALT)
	c.carryAll("the changeover's legs", after, nil)
	c.cycle(w6Depth + 1) // the run-out, then the program change
	mustNil(t, c.edge.Engine.CompleteProcessProductionCutover(c.processID), "CUTOVER")
	run := c.counted()
	c.cycle(w6Depth + 5)
	c.ledger("S6 the changeover", true)

	c.force(1003)
	loads, counts := c.plc.state().Loads, c.counted()
	c.cycle(4)
	loads, counts = c.plc.state().Loads-loads, c.counted()-counts
	c.force(catALT)
	c.cycle(3)
	got, want := map[int64]int64{}, map[int64]int64{}
	for _, r := range c.shareLines() {
		i, n := c.posOf(r.node), counts
		switch {
		case r.node == 0:
		case i >= 0 && c.station[i]:
			n = loads
		default:
			t.Fatalf("draw %+v: a share at a position the cell counter counts, want it in the seat-0 draw", r)
		}
		if r.catid != "1003" || r.part != "" || r.plc != protocol.PLCPartUnplaced {
			t.Fatalf("draw %+v: want a draw of 1003, the part no style pins", r)
		}
		got[r.node] += r.ledger
		want[r.node] = n
	}
	if len(got) != 4 {
		t.Fatalf("1003's shares by seat %v, want one per station position and the seat-0 draw", got)
	}
	for node, n := range got {
		if n != want[node] {
			t.Fatalf("1003's share at seat %d is %d, want its draw of %d (station loads %d, cell counts %d)",
				node, n, want[node], loads, counts)
		}
	}
	l := c.ledger("S6", true)
	c.wantRecord("S6", l, run, c.counted()-run)
	c.confirmedAll("S6")
	c.line("S6", l)
}
