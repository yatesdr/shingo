package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// WHAT THE LINE'S ORDER ROWS STOP. The request gate and the level sweep's dedup
// both read the line's non-terminal orders through orderWorksTheCell. Every
// population below leaves the line's runtime slots empty (the moments the rows
// are read for, when the pointer says nothing), and each keeps the sweep silent:
// it still holds or still owes the line a bin. A person's REQUEST is refused
// only by one that brings the line a bin. The keep-staged exemption (a plain
// refill bound for the claim's spot) is the one row that stops neither, for a
// keep-staged claim.

type cellRow struct {
	name string
	// brings: the order has still to set a bin down on the line.
	brings bool
	make   func(t *testing.T, eng *Engine, db *store.DB, nodeID int64, claim *processes.NodeClaim)
}

func complexRow(uuid string, steps func(*processes.NodeClaim) []protocol.ComplexOrderStep, delivery func(*processes.NodeClaim) string) func(*testing.T, *Engine, *store.DB, int64, *processes.NodeClaim) {
	return func(t *testing.T, _ *Engine, db *store.DB, nodeID int64, claim *processes.NodeClaim) {
		t.Helper()
		mkSwapLeg(t, db, nodeID, uuid, steps(claim), delivery(claim))
	}
}

var cellShuttingRows = []cellRow{
	{"single_robot swap leg, delivery = OutboundDestination", true, complexRow("pop-single",
		BuildSingleSwapSteps, func(c *processes.NodeClaim) string { return c.OutboundDestination })},
	{"two_robot evac before departure, delivery blank", false, complexRow("pop-evac",
		func(c *processes.NodeClaim) []protocol.ComplexOrderStep { _, b := BuildTwoRobotSwapSteps(c); return b },
		func(*processes.NodeClaim) string { return "" })},
	{"release order", false, complexRow("pop-release",
		BuildReleaseSteps, func(c *processes.NodeClaim) string { return c.OutboundDestination })},
	{"move off the line", false, func(t *testing.T, eng *Engine, _ *store.DB, nodeID int64, c *processes.NodeClaim) {
		t.Helper()
		_, err := eng.orderMgr.CreateMoveOrder(&nodeID, 1, c.CoreNodeName, c.OutboundDestination, true,
			orders.Attached("pop-move"))
		testutil.MustNoErr(t, err, "create move off the line")
	}},
}

// spotBoundRetrieve is the order shape a keep-staged refill takes: a plain
// retrieve attributed to the line, delivering to the line's inbound staging.
func spotBoundRetrieve(t *testing.T, eng *Engine, nodeID int64, c *processes.NodeClaim) {
	t.Helper()
	_, err := eng.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Process: &nodeID,
		Empty: c.Role == protocol.ClaimRoleProduce, Quantity: 1, Delivery: c.InboundStaging,
		Source: c.InboundSource, Payload: c.PayloadCode, AutoConfirm: true,
		Origin: orders.Attached("spot-refill")})
	testutil.MustNoErr(t, err, "create spot-bound retrieve")
}

// assertSweepSilent says the level sweep orders nothing for the line, and that a
// person's REQUEST is refused only where the order brings the line a bin
// (gateLineRows): with one that only takes a bin away, or takes one elsewhere,
// the REQUEST goes and Core orders the two.
func assertSweepSilent(t *testing.T, eng *Engine, db *store.DB, nodeID int64, brings bool, why string) {
	t.Helper()
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "node")
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime")
	if rt.ActiveOrderID != nil || rt.StagedOrderID != nil {
		t.Fatalf("fixture drift: runtime slots must be nil to isolate arm 2 (%s)", why)
	}
	if gerr := eng.guardLineRequest(node, rt, keeperClaim(t, db, nodeID)); (gerr != nil) != brings {
		t.Errorf("the request gate says %v while %s, want a refusal: %v", gerr, why, brings)
	}
	before := countLineAsks(t, db)
	eng.sweepCellLevels()
	if after := countLineAsks(t, db); after != before {
		t.Errorf("the level sweep asked (orders %d -> %d) while %s", before, after, why)
	}
}

// countLineAsks counts the orders that could be the level keeper asking for the
// line: everything except a keep-staged refill, a plain retrieve to the line's
// inbound staging, which the keep-staged keeper sends on its own to top up a
// bare spot whatever the line is doing.
func countLineAsks(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM orders o WHERE NOT (
		o.order_type IN ('retrieve','retrieve_empty') AND o.delivery_node IN (
			SELECT keep_staged_node FROM style_node_claims WHERE keep_staged_node <> ''))`).Scan(&n), "count line asks")
	return n
}

func TestLineRows_WhatEachStops(t *testing.T) {
	t.Parallel()
	for _, row := range cellShuttingRows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, claimID := keeperFixture(t)
			setLevel(t, db, nodeID, claimID, 0)
			row.make(t, eng, db, nodeID, keeperClaim(t, db, nodeID))
			assertSweepSilent(t, eng, db, nodeID, row.brings, row.name+" is live at the line")
		})
	}
}

// A plain retrieve bound for the line's inbound staging works the cell for a
// claim that keeps no spare: nothing distinguishes it from any other delivery
// the line is owed.
func TestSpotBoundRetrieve_SilencesTheSweepForAnOrdinaryClaim(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	setLevel(t, db, nodeID, claimID, 0)
	spotBoundRetrieve(t, eng, nodeID, keeperClaim(t, db, nodeID))
	assertSweepSilent(t, eng, db, nodeID, false, "a plain retrieve to inbound staging is queued")
}

// THE WAIT NODE, which nothing pinned. The full two-robot supply holds at the
// inbound staging node for the swap release; the changeover supply holds at
// the same node for the ready release. Keep-staged's short tail waits on the
// same node, so the release doors and cellSetFor see one node in both shapes.
func TestTwoRobotSupply_WaitsAtInboundStaging(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		claim := goldenClaim(role, protocol.SwapModeTwoRobot, "P-FROM", false)
		supply, _ := BuildTwoRobotSwapSteps(claim)
		assertOneStationWait(t, supply, claim.InboundStaging, "swap", string(role)+" steady supply")

		to := goldenClaim(role, protocol.SwapModeTwoRobot, "P-TO", false)
		d := BuildSwapChangeoverSteps(claim, to, "", "")
		if d.supply == nil || d.evac == nil {
			t.Fatalf("%s: two_robot changeover lost one of its two orders (supply + evac)", role)
		}
		assertOneStationWait(t, d.SupplySteps(), to.InboundStaging, "ready", string(role)+" changeover supply")
	}
}

func assertOneStationWait(t *testing.T, steps []protocol.ComplexOrderStep, node, purpose, what string) {
	t.Helper()
	var waits []protocol.ComplexOrderStep
	for _, s := range steps {
		if s.Action == protocol.ActionWait {
			waits = append(waits, s)
		}
	}
	if len(waits) != 1 {
		t.Fatalf("%s: %d waits, want 1: %+v", what, len(waits), steps)
	}
	if waits[0].Node != node || waits[0].Purpose != purpose || waits[0].WaitKind != waitKindStation {
		t.Errorf("%s: wait = (%q, %q, %q), want (%q, %q, %q)", what,
			waits[0].Node, waits[0].Purpose, waits[0].WaitKind, node, purpose, waitKindStation)
	}
}

// THE SAME ROWS FOR A KEEP-STAGED LINE. The keep-staged exemption excuses a plain
// order bound for the claim's spot and nothing else.
func TestLineRows_WhatEachStops_KeepStaged(t *testing.T) {
	t.Parallel()
	for _, row := range cellShuttingRows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, claimID := keeperFixture(t)
			setLevel(t, db, nodeID, claimID, 0)
			markKeepStaged(t, db, claimID)
			row.make(t, eng, db, nodeID, keeperClaim(t, db, nodeID))
			assertSweepSilent(t, eng, db, nodeID, row.brings, row.name+" is live at a keep-staged line")
		})
	}
}

// THE ROW THAT FLIPS. For a keep-staged claim a plain retrieve bound for its
// spot is a refill: it brings the line no bin, so it neither refuses the line's
// REQUEST nor silences the level keeper. Before isSpotRefill it did both, for
// the whole trip, and for ever with a dry market (E20).
func TestSpotBoundRetrieve_LeavesAKeepStagedCellOpen(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	setLevel(t, db, nodeID, claimID, 0)
	markKeepStaged(t, db, claimID)
	claim := keeperClaim(t, db, nodeID)
	spotBoundRetrieve(t, eng, nodeID, claim)

	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "node")
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime")
	if gerr := eng.guardLineRequest(node, rt, claim); gerr != nil {
		t.Errorf("a refill bound for the spot refused the line's request: %v", gerr)
	}
	before := countOrders(t, db)
	eng.sweepCellLevels()
	if after := countOrders(t, db); after == before {
		t.Errorf("the level sweep asked for nothing while the only order at the line was a refill bound for the spot")
	}
}

// markKeepStaged names the claim's inbound staging as its keep-staged node
// straight on the row: these tests are about the two readers of
// orderWorksTheCell, not the config door that admits the name.
func markKeepStaged(t *testing.T, db *store.DB, claimID int64) {
	t.Helper()
	_, err := db.DB.Exec(`UPDATE style_node_claims SET keep_staged_node=inbound_staging WHERE id=?`, claimID)
	testutil.MustNoErr(t, err, "keep_staged_node")
}
