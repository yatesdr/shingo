// A line with no bin on it, filled end to end across the two modules by every
// button, in every swap mode.
//
//go:build docker

package scenarios

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"

	corebins "shingocore/store/bins"

	edgeconfig "shingoedge/config"
	edgeengine "shingoedge/engine"
	"shingoedge/engine/releasefake"
	edgeharness "shingoedge/testharness"
)

// TestScenario_BareLine_EveryButtonFillsIt drives each button on a bare line
// against the real Core engine and fleet simulator (the keep-staged recovery
// cell without a staged spare), in every swap mode, and carries what it made to
// the end: one new bin on the line, and one on a press's paired position. The
// button sends the line's whole swap and Core leaves out the lift of a bin that
// is not there (dispatch fitToFloor). Core is told what a plant tells it, the
// claims and the demand episodes, which it reads before it fetches for a bare
// paired position.
func TestScenario_BareLine_EveryButtonFillsIt(t *testing.T) {
	t.Parallel()
	type door struct {
		name  string
		role  protocol.ClaimRole
		press func(c *ksrCell) error
	}
	doors := []door{
		{"material request", protocol.ClaimRoleConsume, func(c *ksrCell) error {
			_, err := c.edge.Engine.RequestNodeMaterial(c.nodeID, 1)
			return err
		}},
		{"produce request", protocol.ClaimRoleProduce, func(c *ksrCell) error {
			_, err := c.edge.Engine.RequestProduceSwap(c.nodeID, 0)
			return err
		}},
		{"empty-bin request", protocol.ClaimRoleProduce, func(c *ksrCell) error {
			_, err := c.edge.Engine.RequestEmptyBin(c.nodeID, ksrPartA, nil)
			return err
		}},
	}
	for _, mode := range protocol.ConfigurableSwapModes() {
		for _, d := range doors {
			t.Run(fmt.Sprintf("%s/%s", mode, d.name), func(t *testing.T) {
				t.Parallel()
				c := newKsrCell(t, ksrOpts{role: d.role, mode: mode, plain: true, mirror: true, episodes: true})
				c.takeLineBinOff()
				c.settle()
				c.fill(d.name, func() { mustNil(t, d.press(c), d.name+" on a bare line") })
				if on := c.binsAt(ksrDeck); mode == protocol.SwapModeTwoRobotPressIndex && len(on) != 1 {
					t.Errorf("the paired position holds %d bins, want 1", len(on))
				}
			})
		}
	}
}

// TestScenario_BareLine_AWholeSwapStillFillsIt: the operator presses REQUEST
// just after the Edge started, before it has heard Core, so the Edge cannot
// tell that the line is bare and sends its whole swap. Stock stands at the
// source. Once Core has scanned until nothing more moves, with the fleet
// carrying what it is given and the operator releasing and confirming, a new
// bin should stand on the line. The same press with the line's bin in place,
// and the 2-Robot Swap on the bare line, are the controls.
// cost: 12 leaves, each its own Core, Edge and databases, run until nothing more moves: the Edge sends the
// swap and Core fits it, so only both show a bin on the line.
func TestScenario_BareLine_AWholeSwapStillFillsIt(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeSequential,
		protocol.SwapModeTwoRobot} {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
			for _, bare := range []bool{true, false} {
				line := "the line's bin in place"
				if bare {
					line = "a bare line"
				}
				t.Run(fmt.Sprintf("%s/%s/%s", mode, role, line), func(t *testing.T) {
					t.Parallel()
					newKsrCell(t, ksrOpts{role: role, mode: mode, plain: true, bareSpot: true}).wholeSwapFills(line, bare)
				})
			}
		}
	}
}

// TestScenario_BarePairedPosition_AnIndexSwapStillFillsTheLine: the same press on an Index Swap whose
// paired position is bare, with Core told what a plant tells it. The index leg finds nothing to lift
// there, so Core fetches it a bin from the claim's inbound source (Allocator.reanchorVacantPickup) and
// a new bin should stand on the line, whichever robot refills the paired position. When Robot 2 does,
// its one order has both pickups at that source, and the bin fetched should be another than the one
// its refill already holds. A leg whose claim or episode Core does not hold is not fetched for
// (TestVacantPickup_PickupsTheFallbackLeavesAlone).
// cost: 8 leaves, each its own Core, Edge and databases, run until nothing more moves: the pair is the
// Edge's and the bin fetched for it Core's.
func TestScenario_BarePairedPosition_AnIndexSwapStillFillsTheLine(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, flipped := range []bool{false, true} {
			for _, bare := range []bool{true, false} {
				refill, line := "Robot 1 refills", "the line's bin in place"
				if flipped {
					refill = "Robot 2 refills"
				}
				if bare {
					line = "a bare line"
				}
				t.Run(fmt.Sprintf("%s/%s/%s", role, refill, line), func(t *testing.T) {
					t.Parallel()
					newKsrCell(t, ksrOpts{role: role, mode: protocol.SwapModeTwoRobotPressIndex, plain: true, bareSpot: true,
						mirror: true, episodes: true, flipped: flipped}).wholeSwapFills(line+", the paired position bare", bare)
				})
			}
		}
	}
}

// TestScenario_WrongBinOnThePairedPosition_CoreTakesItHome: the same press
// again, with a bin the line's claim cannot use on the paired position (another
// part, or a full where an empty belongs). The Edge does not clear it, whatever
// it has heard, so the pair arrives alone. Core should take the wrong bin home,
// fetch the index leg another from the claim's source, and a new bin should
// stand on the line.
// cost: 4 leaves, each its own Core, Edge and databases, run until nothing more moves: the Edge sends the pair
// past the wrong bin and Core sees to it.
func TestScenario_WrongBinOnThePairedPosition_CoreTakesItHome(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, flipped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/flipped=%t", role, flipped), func(t *testing.T) {
				t.Parallel()
				c := newKsrCell(t, ksrOpts{role: role, mode: protocol.SwapModeTwoRobotPressIndex, plain: true, bareSpot: true,
					mirror: true, episodes: true, flipped: flipped})
				part, carrier := ksrPartB, c.typeB
				if role == protocol.ClaimRoleProduce {
					part, carrier = ksrPartA, c.typeA
				}
				coreDB := c.core.eng.DB()
				deck, err := coreDB.GetNodeByName(ksrDeck)
				mustNil(t, err, "the paired position")
				wrong := &corebins.Bin{BinTypeID: carrier.ID, Label: "KSR-WRONG", NodeID: &deck.ID, Status: "available"}
				mustNil(t, coreDB.CreateBin(wrong), "the wrong bin")
				mustNil(t, coreDB.SetBinManifest(wrong.ID, `{"items":[]}`, part, 40), "its manifest")
				mustNil(t, coreDB.ConfirmBinManifest(wrong.ID, ""), "its confirm")

				c.wholeSwapFills("the paired position holding a wrong bin", false)
				on := c.binsAt(ksrDeck)
				if len(on) != 1 || on[0].Label == wrong.Label || on[0].BinTypeID != c.typeA.ID {
					c.dump("at rest")
					t.Errorf("the paired position holds %d bins, want the one its refill brought", len(on))
				}
			})
		}
	}
}

// wholeSwapFills presses REQUEST on an Edge that has not heard Core, checks
// that the whole swap went (no plain delivery) and fails unless a new bin
// stands on the line at the end.
func (c *ksrCell) wholeSwapFills(line string, bare bool) {
	c.t.Helper()
	if bare {
		c.takeLineBinOff()
		c.settle()
		c.lineHolds("before the press")
	}
	before := c.lastID()
	c.restartEdge(c.operatorRequest)
	made := c.newRows(before)
	for _, o := range made {
		if o.OrderType != protocol.OrderTypeComplex {
			c.dump("the press")
			c.t.Fatalf("fixture: the press made a plain %s order %d, want the whole swap", o.OrderType, o.ID)
		}
	}
	if len(made) == 0 {
		c.t.Fatal("fixture: the press made no order")
	}
	passes := c.carryToRest(before)
	on := c.binsAt(ksrLine)
	if len(on) == 1 && on[0].Label != "KSR-LINE-BIN" && on[0].BinTypeID == c.typeA.ID {
		return
	}
	c.dump("at rest")
	var orders []string
	for _, o := range c.newRows(before) {
		orders = append(orders, c.legRow(fmt.Sprintf("order %d to %s", o.ID, o.DeliveryNode), o))
	}
	c.t.Fatalf("%s, stock at the source: nothing moves any more after %d passes and no new bin is on the line (it "+
		"holds %d)\n%s", line, passes, len(on), strings.Join(orders, "\n"))
}

// restartEdge stops the Edge and boots another on the same database, runs
// press before the new one has heard Core, then puts it on the bus as a booted
// Edge is (its watch list, its heartbeat, its register).
func (c *ksrCell) restartEdge(press func()) {
	c.t.Helper()
	db, kicks := c.edge.DB, newKickClock()
	c.edge.Engine.Stop()
	eng := edgeengine.New(edgeengine.Config{AppConfig: &edgeconfig.Config{StationUID: "edge.test"}, DB: db,
		LogFunc: c.t.Logf, DemandReconcileClock: kicks, AskClock: c.taps})
	eng.SetReleasePointSource(releasefake.DB{DB: db})
	eng.Start()
	c.t.Cleanup(eng.Stop)
	c.kick = <-kicks.took
	c.edge = edgeharness.WireEdge(c.t, eng, db, "edge.test")
	if c.ship != nil {
		c.ship = shipLog(c.t, eng, db, "edge.test")
	}
	if ok, _ := eng.BinsActable(); ok {
		c.t.Fatal("fixture: the restarted Edge can read its bins copy before it has heard Core")
	}
	press()
	c.bus = harness.NewBus(c.t, c.edgeSide(), harness.CoreSide{CoreStore: c.core.eng.DB(), CoreIngestor: c.side.Ingestor})
	harness.StartBinsFeed(c.t, c.bus, c.side.Data, c.edge)
	c.registerEdge()
	c.settle()
}

// carryToRest runs the world until ten passes in a row change nothing, and
// returns the passes it took: messages flow, Core scans, the fleet carries
// every order it has, a leg staged at its wait is released and a delivered
// order confirmed. It decides nothing: an order Core holds stays held.
func (c *ksrCell) carryToRest(after int64) int {
	c.t.Helper()
	disp := edgeengine.ReleaseDisposition{CalledBy: "ksr-operator"}
	reads := func() string {
		var b strings.Builder
		for _, o := range c.newRows(after) {
			co := c.coreOf(o)
			fmt.Fprintln(&b, o.ID, o.Status, co.Status, co.QueueCause, c.vendorState(co.VendorOrderID))
		}
		return b.String()
	}
	pass, still := 0, 0
	for last := ""; still < 10; pass++ {
		if pass > 200 {
			c.dump("no rest")
			c.t.Fatal("the world still moves after 200 passes")
		}
		c.tick()
		c.fleetStep()
		for _, o := range c.newRows(after) {
			edge, co := c.edgeRow(o.ID), c.coreOf(o)
			if edge.Status == protocol.StatusDelivered {
				mustNil(c.t, c.edge.Engine.OrderManager().ConfirmDelivery(o.ID, 1), "confirm")
				continue
			}
			view := c.core.sim.GetOrder(co.VendorOrderID)
			if o.OrderType != protocol.OrderTypeComplex || view == nil || protocol.IsTerminal(co.Status) {
				continue
			}
			switch {
			case view.State == "CREATED", view.State == "WAITING" && view.Complete:
				c.drive(co, "RUNNING")
			case view.State == "RUNNING" && view.Complete:
				c.drive(co, "FINISHED")
			case view.State == "RUNNING":
				c.drive(co, "WAITING")
			case view.State == "WAITING" && edge.Status == protocol.StatusStaged:
				if err := c.edge.Engine.ReleaseOrderWithLineside(o.ID, disp); err != nil {
					c.t.Logf("release of order %d: %v", o.ID, err)
				}
				c.settle()
			}
		}
		if now := reads(); now != last {
			last, still = now, 0
		} else {
			still++
		}
		time.Sleep(10 * time.Millisecond)
	}
	return pass
}
