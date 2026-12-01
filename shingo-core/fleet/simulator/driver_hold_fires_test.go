//go:build sim

package simulator

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingocore/config"
	"shingocore/fleet"
)

// stubGate holds every placement behind a fixed owner, so the driver's
// not-a-queue diagnostic can be driven without an engine.
type stubGate struct {
	blocker *int64 // the owner the gate reports for the blocking bin
}

func (g stubGate) CanEnterPosition(vendorOrderID, location, action string) fleet.PositionHold {
	if action != protocol.ActionDropoff {
		return fleet.PositionHold{}
	}
	return fleet.PositionHold{
		Held:             true,
		Reason:           "stub: position occupied",
		BlockerClaimedBy: g.blocker,
	}
}

// TestNotAQueueFiresImmediatelyWhenNobodyOwnsTheBlocker: behind a blocker
// claimed by nobody the hold can never clear, since nothing is scheduled to
// move that bin, so the driver says it is not a queue on the hold's first tick.
//
// Scar: in seeded runs of the demo plant two robots and two lineside positions
// were lost about two and a half minutes in, behind bins nobody claimed, and the
// one log line read like an ordinary wait. The five-minute bound would have
// named it only at minute five.
func TestNotAQueueFiresImmediatelyWhenNobodyOwnsTheBlocker(t *testing.T) {
	d, s, m, em := newTestDriver(t, testCfgNoFail(), 1)
	_ = em // the emitter is not asserted here; the hold is the behaviour under test
	s.SetPositionGate(stubGate{blocker: nil})

	vid := mkTransport(t, s, "o1") // JackLoad@A, JackUnload@B
	runTicks(d, m, 20)             // through both transits, well inside the five-minute bound

	p := d.progress[vid]
	if p == nil || p.heldAt != "B" {
		t.Fatalf("order %s should be held at B, got %+v", vid, p)
	}
	if !p.heldWarned {
		t.Fatalf("a hold behind a blocker NOBODY owns fired no not-a-queue line in %s of holding — "+
			"the case is settled at tick one and must not wait out the five-minute bound",
			5*time.Second)
	}
}

// TestNotAQueueKeepsTheBoundWhenAnOrderOwnsTheBlocker: a blocker another order
// owns may be a genuine queue (that order finishes and its bin leaves), so the
// diagnostic stays silent inside unresolvableHoldAfter and fires past it. The
// manual clock makes the bound simulated time.
func TestNotAQueueKeepsTheBoundWhenAnOrderOwnsTheBlocker(t *testing.T) {
	d, s, m, em := newTestDriver(t, testCfgNoFail(), 1)
	_ = em
	owner := int64(42)
	s.SetPositionGate(stubGate{blocker: &owner})

	vid := mkTransport(t, s, "o1")
	runTicks(d, m, int(4*time.Minute/time.Second))

	p := d.progress[vid]
	if p == nil || p.heldAt != "B" {
		t.Fatalf("order %s should be held at B, got %+v", vid, p)
	}
	if p.heldWarned {
		t.Fatalf("the not-a-queue line fired inside the bound (%s) behind an OWNED blocker — that "+
			"is a queue shape, and the bound exists so the diagnostic cannot cry deadlock on it",
			unresolvableHoldAfter)
	}

	// Past the bound it does fire: an owned blocker that out-waits the longest
	// genuine queue is no longer presumptively a queue either.
	runTicks(d, m, int(unresolvableHoldAfter/time.Second)+1)
	if !d.progress[vid].heldWarned {
		t.Fatalf("the not-a-queue line never fired after %s behind an owned blocker", unresolvableHoldAfter)
	}
}

func testCfgNoFail() (c config.SimConfig) {
	c.TransitTime = 5 * time.Second
	c.JitterPct = 0
	c.FailRate = 0
	return c
}
