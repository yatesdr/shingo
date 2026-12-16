// S7, the restart: the Edge restarts mid-run and mid-changeover.
//
//go:build docker

package scenarios

import (
	"fmt"
	"testing"
)

// TestCatid4x2_S7_Restart: a mixed cell (both counting paths) holding an
// unmapped part's draws restarts mid-run, then mid-changeover after the
// program has changed to ALT's part with a position's legs held back. Nothing
// is counted twice at either counter; the shares come back as they were; the
// monitor's first read after the restart is the part already standing, so
// the counted-part force does not fire on it (it waits for the press to
// change again) while the gate is red; once the held legs land, the gated
// declaration completes the changeover.
func TestCatid4x2_S7_Restart(t *testing.T) {
	t.Parallel()
	c := newW6Cell(t, w6Opts{station: []int{0, 1, 3}, window: w6ShortWindow, migrate: true})
	c.cycle(10)
	c.force(1003) // a spell on a part no style pins: its draws are left on no cart
	c.cycle(3)
	c.force(catRUN)
	c.cycle(4)
	held := c.shareLines()
	if len(held) == 0 {
		t.Fatal("the unmapped spell left nothing on no cart: no draw row with a share")
	}

	c.restart("mid-run")
	c.cycle(6)
	c.ledger("S7 after the restart mid-run", false)
	c.sameShares("S7 after the restart mid-run", held)

	after := c.startChangeover(c.alt)
	c.change(catALT)
	c.carryAll("the changeover's legs", after, map[int]bool{4: true})
	c.cycle(w6Depth + 1) // the run-out, then the program change to ALT
	run := c.counted()
	c.cycle(w6Depth + 2) // ALT's first counts, before the restart
	mark := c.boot.log.mark()
	c.restart("mid-changeover")
	c.cycle(3) // and after it
	c.ledger("S7 after the restart mid-changeover", false)
	c.waitFor("the window closed on the part standing at the restart", c.declared(), func() bool {
		return c.boot.log.since(mark, fmt.Sprintf("predicate held on CATID %d", catALT), "waiting on", "not cut over")
	})
	if c.boot.log.since(mark, "counted on the target since the change") {
		t.Fatal("the counted-part force fired on the part standing at the restart")
	}
	if co := c.open(); co == nil {
		t.Fatalf("the changeover completed on the part standing at the restart, with its gate red: %s",
			describeChangeovers(c.changeovers()))
	}

	c.carryAll("the held legs", after, nil)
	c.waitFor("the gated declaration completes the changeover", c.declared(), func() bool {
		return c.open() == nil
	})
	if co := c.changeovers()[0]; co.TriggeredBy != "auto-catid" || c.active() != c.alt {
		t.Fatalf("changeover #%d completed by %q, the cell on %d; want the gated declaration onto ALT", co.ID,
			co.TriggeredBy, c.active())
	}
	c.cycle(4)
	l := c.ledger("S7", false)
	c.sameShares("S7", held)
	c.wantRecord("S7", l, run, c.counted()-run)
	c.confirmedAll("S7")
	c.line("S7", l)
}

// sameShares fails unless the draw rows with a share, the wrong part or
// off-plan, are the rows they were: none gone, none written again.
func (c *w6Cell) sameShares(label string, was []w6Line) {
	c.t.Helper()
	now := c.shareLines()
	if len(now) != len(was) {
		c.t.Fatalf("%s: shares %+v, want them as they were: %+v", label, now, was)
	}
	for i := range now {
		a, b := now[i], was[i]
		if a.era != b.era || a.id != b.id || a.ledger != b.ledger {
			c.t.Fatalf("%s: share %+v, was %+v", label, a, b)
		}
	}
}
