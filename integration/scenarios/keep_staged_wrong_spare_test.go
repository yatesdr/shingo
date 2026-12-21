// A bin that is not the spare on a keep-staged spot, with the line's own swap
// queued at Core for that spot, end to end. The call found the spot bare and
// the market dry, so its swap fetches from the market and stages its carrier
// on the spot; a bin of the other style then lands there, and Core holds the
// swap queued at its staging stop (dropoff occupied). Running, the keeper takes
// the bin home past the queued swap, Core sends the swap once the bin is
// lifted, and the spare is ordered after it. Stopped by a person, nothing
// moves, and the tile names the bin until the person restarts keep-staged.
//
//go:build docker

package scenarios

import (
	"context"
	"slices"
	"testing"

	"shingo/protocol"

	"shingocore/dispatch"
	corebins "shingocore/store/bins"

	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// ksrWrongLabel is the label of the bin of B that lands on the spot.
const ksrWrongLabel = "KSR-WRONG"

// TestScenario_KeepStagedWrongSpare_TakenHomePastTheLinesQueuedSwap: keep-staged
// running. The call found the spot bare and A's market dry, so its swap fetches
// from the market and stages its carrier on the spot; then a bin of B lands on
// the spot, then stock of A, and Core holds the swap queued at its staging stop
// (dropoff-occupied). The keeper's next pass takes the bin home past the queued
// swap; once it is lifted Core sends the swap, which runs to the end with
// nothing ordered for the spot, and the spare is ordered after it.
func TestScenario_KeepStagedWrongSpare_TakenHomePastTheLinesQueuedSwap(t *testing.T) {
	t.Parallel()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, bareSpot: true,
		dryA: true})
	before := c.lastID()
	c.operatorRequest()
	c.tick()
	legs := c.wrongBinUnderTheQueuedSwap(before)
	c.sweep()
	c.wrongBinGoesHomeThenTheSwap(legs)
}

// TestScenario_KeepStagedWrongSpare_APersonsStopHoldsItUntilTheRestart:
// keep-staged stopped by a person at the spot (Pat cancelled its refill of the
// bare spot). The line's own auto-reorder asks for its swap, which a person's
// stop does not stop, and it ends queued behind a bin of B as in the running
// case. Over the keeper's passes nothing moves: the bin stands, the swap stays
// queued, and the line's tile names the bin and the spot and says to move it or
// restart keep-staged. Pat's restart from the tile then runs it as running.
func TestScenario_KeepStagedWrongSpare_APersonsStopHoldsItUntilTheRestart(t *testing.T) {
	t.Parallel()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, bareSpot: true,
		dryA: true, nodeList: true})
	screen, err := c.edge.DB.CreateOperatorStation(stations.Input{ProcessID: c.processID, Code: "KSR-SCREEN",
		Name: "KSR-SCREEN", Enabled: true})
	mustNil(t, err, "the line's screen")
	_, err = c.edge.Engine.StationService().SetNodes(screen, []string{ksrLine})
	mustNil(t, err, "the line on its screen")

	// ── keep-staged stopped by a person: its refill of the bare spot, cancelled ──
	c.sweep()
	var refill domain.Order
	c.eventually("the keeper's refill of the bare spot", func() bool {
		for _, o := range c.live() {
			if ksrIsRetrieve(o.OrderType) && o.DeliveryNode == ksrSpot {
				refill = o
				return true
			}
		}
		return false
	})
	mustNil(t, c.edge.Engine.OrderManager().CancelOrderByPerson(refill.ID, "Pat"), "Pat cancels the refill")
	c.settle()
	if st, _, err := processes.KeepStagedState(c.edge.DB.DB, c.nodeID); err != nil || st.Held != domain.HoldPerson {
		t.Fatalf("keep-staged holds %+v (%v) after Pat's cancel, want a person's stop", st, err)
	}

	// ── the line's auto-reorder asks: a person's REQUEST would restart keep-staged ──
	before := c.lastID()
	c.levelKeeper()
	c.tick()
	legs := c.wrongBinUnderTheQueuedSwap(before)

	// ── THE HELD INTERVAL: the keeper's passes move nothing ──
	want := "Keep-staged is stopped and bin " + ksrWrongLabel + " blocks " + ksrSpot + ". Move it, or restart keep-staged."
	c.sweep()
	c.eventually("the line's tile to name the bin on the spot", func() bool {
		return c.edge.Engine.KeepStagedNote(ksrLine).Note == want
	})
	for i := 0; i < 3; i++ {
		c.sweep()
		c.tick()
	}
	c.sweep() // returns once the pass before it has ended
	for _, o := range c.rows() {
		if o.OrderType == protocol.OrderTypeMove && o.SourceNode == ksrSpot {
			c.dump("a take-home under the stop")
			t.Fatalf("order %d takes a bin off %s while Pat's stop holds keep-staged", o.ID, ksrSpot)
		}
	}
	if b := c.wrongBin(); c.nodeName(b.NodeID) != ksrSpot {
		t.Fatalf("the wrong bin is at %q under the stop, want it still on %s", c.nodeName(b.NodeID), ksrSpot)
	}
	for _, l := range legs {
		if co, e := c.coreOf(l), c.edgeRow(l.ID); co.VendorOrderID != "" || co.Status != protocol.StatusQueued ||
			e.Status != protocol.StatusQueued {
			t.Fatalf("leg %d reads %s at Core (vendor %q) and %s at Edge under the stop, want queued at both",
				l.ID, co.Status, co.VendorOrderID, e.Status)
		}
	}
	view, err := c.edge.Engine.StationService().BuildView(context.Background(), screen)
	mustNil(t, err, "the line's screen")
	tile := slices.IndexFunc(view.Nodes, func(nv domain.StationNodeView) bool { return nv.Node.CoreNodeName == ksrLine })
	if tile < 0 {
		t.Fatalf("the screen draws no tile for %s", ksrLine)
	}
	if nv := view.Nodes[tile]; nv.KeepStagedNote != want || !nv.KeepStagedRestart {
		t.Fatalf("the tile's keep-staged note %q (restart offered %v), want %q with the restart offered",
			nv.KeepStagedNote, nv.KeepStagedRestart, want)
	}

	// ── Pat's restart from the tile: as running ──
	mustNil(t, c.edge.Engine.RestartKeeper(c.nodeID, domain.KeeperKeepStaged), "Pat restarts keep-staged")
	c.wrongBinGoesHomeThenTheSwap(legs)
}

// wrongBinUnderTheQueuedSwap is the case both pins run: the line's swap the
// Edge made since before, against a bare spot and a dry market, fetching from
// the market and staging on the spot; then a full of B lands on the spot and
// two fulls of A in A's market, written into Core's store and pushed to the
// Edge's copy. Core's scan then holds the supply at its staging stop
// (dropoff-occupied), and neither leg goes. It returns the legs.
func (c *ksrCell) wrongBinUnderTheQueuedSwap(before int64) []domain.Order {
	c.t.Helper()
	var legs []domain.Order
	for _, o := range c.newRows(before) {
		switch {
		case o.OrderType == protocol.OrderTypeComplex:
			legs = append(legs, o)
		case o.DeliveryNode == ksrSpot && !protocol.IsTerminal(o.Status):
			c.t.Fatalf("the call ordered %d for the spot, want only the line's swap", o.ID)
		}
	}
	if len(legs) != 2 {
		c.dump("the call")
		c.t.Fatalf("the call made %d swap legs, want 2", len(legs))
	}
	db := c.core.eng.DB()
	full := func(label, part string, bt *corebins.BinType, at string) {
		n, err := db.GetNodeByDotName(at)
		mustNil(c.t, err, "node "+at)
		b := &corebins.Bin{BinTypeID: bt.ID, Label: label, NodeID: &n.ID, Status: "available"}
		mustNil(c.t, db.CreateBin(b), "bin "+label)
		mustNil(c.t, db.SetBinManifest(b.ID, `{"items":[]}`, part, 40), "manifest "+label)
		mustNil(c.t, db.ConfirmBinManifest(b.ID, ""), "confirm "+label)
	}
	full(ksrWrongLabel, ksrPartB, c.typeB, ksrSpot)
	full("KSR-A1", ksrPartA, c.typeA, ksrMktA+"-1")
	full("KSR-A2", ksrPartA, c.typeA, ksrMktA+"-2")
	c.bus.PushBins()
	c.tick()
	held := false
	for _, l := range legs {
		co := c.coreOf(l)
		if co.VendorOrderID != "" || co.Status != protocol.StatusQueued {
			c.dump("the swap behind the wrong bin")
			c.t.Fatalf("leg %d reads %s at Core (vendor %q) with a bin of B on its staging spot, want queued",
				l.ID, co.Status, co.VendorOrderID)
		}
		held = held || co.QueueCause == string(dispatch.CauseDropoffOccupied)
	}
	if !held {
		c.dump("the swap behind the wrong bin")
		c.t.Fatalf("no leg is held at its staging stop (%s)", dispatch.CauseDropoffOccupied)
	}
	return legs
}

// wrongBin is the bin of B that landed on the spot, wherever it stands now.
func (c *ksrCell) wrongBin() *corebins.Bin {
	c.t.Helper()
	bins, err := c.core.eng.DB().ListBins()
	mustNil(c.t, err, "bins")
	for _, b := range bins {
		if b.Label == ksrWrongLabel {
			return b
		}
	}
	c.t.Fatalf("no bin %s", ksrWrongLabel)
	return nil
}

// wrongBinGoesHomeThenTheSwap is the running end of both pins, from the
// keeper's pass that takes the bin home: the take-home made while the swap is
// queued, carried to B's market; the swap sent once the bin is lifted and run
// to the end with nothing ordered for the spot meanwhile; then one refill,
// which lands the spare.
func (c *ksrCell) wrongBinGoesHomeThenTheSwap(legs []domain.Order) {
	c.t.Helper()
	var home domain.Order
	c.eventually("the keeper's take-home of the wrong bin", func() bool {
		for _, o := range c.live() {
			if o.OrderType == protocol.OrderTypeMove && o.SourceNode == ksrSpot {
				home = o
				return true
			}
		}
		return false
	})
	wrong := c.wrongBin()
	if co := c.coreOf(home); coreCart(co) == nil || *coreCart(co) != wrong.ID {
		c.dump("the take-home")
		c.t.Fatalf("the take-home holds bin %v at Core, want the wrong bin %d", coreCart(co), wrong.ID)
	}
	c.driveUntil("the wrong bin taken home to B's market", func() bool {
		c.fleetStep()
		b := c.wrongBin()
		return c.inB(b.NodeID)
	})
	refills := func() []domain.Order {
		var out []domain.Order
		for _, o := range c.rows() {
			if ksrIsRetrieve(o.OrderType) && o.DeliveryNode == ksrSpot && o.Status != protocol.StatusCancelled {
				out = append(out, o)
			}
		}
		return out
	}
	none := func(stage string) {
		c.t.Helper()
		if r := refills(); len(r) != 0 {
			c.dump("a refill under the swap")
			c.t.Fatalf("%s: the keeper ordered %d refill(s) while the line's swap is live, want none", stage, len(r))
		}
	}
	none("the bin lifted")
	c.finishSwap("the swap that waited for the spot", legs, none)
	c.driveUntil("the spare refilled after the swap", func() bool {
		c.fleetStep()
		return c.spareOnSpot() != nil
	})
	if r := refills(); len(r) != 1 {
		c.dump("the refill after the swap")
		c.t.Fatalf("the keeper ordered %d refill(s) after the swap, want 1", len(r))
	}
}
