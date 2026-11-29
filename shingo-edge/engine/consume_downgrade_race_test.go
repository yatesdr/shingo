package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// ── W1: THE DOUBLE-SUPPLY RACE ────────────────────────────────────────────
//
// One run of the demo plant (plants/master.yaml [demo] today) on 2026-08-31 lost four cells to the same three
// seconds. The trace at ALN_004, wall clock:
//
//	05:51:45  bin_picked_up: bin=24 at=ALN_004         the swap lifts the old carrier
//	05:51:46  autoreorder eval: gate=no_bin_bound      ticks held, evaluator asleep
//	05:51:50  uop_adjustment: bound bin 24 to ALN_004  Core's intermediate dropoff re-arms it
//	05:51:52  autoreorder eval: remaining=13 canAccept=true reason=
//	05:51:52  [request-material] ALN_004 is empty (no bin), downgrading single_robot
//	05:51:52  [orders] create: type=move id=77 -> ALN_004
//	05:51:54  the in-flight swap sets ITS OWN bin down at ALN_004
//	05:51:56  order 137 HOLDING at ALN_004 — cannot place onto an occupied position
//
// and order 137 never moved again. It was written into ALN_004's ActiveOrderID,
// so CanAcceptOrders answered "active order in progress" forever and the removal
// that would have freed the position could never be raised. A machine, a robot
// and a carrier, locked together until a person intervenes.
//
// THE POPULATION THESE CASES HAVE TO REPRODUCE is the state of that cell at
// 05:51:52, and the part that is hard to believe is that BOTH runtime order
// pointers are empty. The swap's own pickup nulled ActiveOrderID at :45 —
// correctly, for reasons handler_bin_picked_up.go carries a Springfield incident
// about — and a single_robot swap has no staged leg. So the runtime says nothing
// at all, while orders.process_node_id still names the cell. That row is the
// witness, and asking it is the whole fix.

// spokenForFixture seeds a consume cell mid-swap: single_robot, below its
// reorder point, with Core answering the head position's occupancy.
//
// occupied selects which half of the swap Core is asked about: false is the
// pickup→delivery gap the race lives in, true is the same cell once the carrier
// has landed.
func spokenForFixture(t *testing.T, occupied bool) (*Engine, *store.DB, int64) {
	t.Helper()
	return spokenForFixtureAs(t, occupied, protocol.ClaimRoleConsume)
}

// spokenForFixtureAs is spokenForFixture with the cell's role: the same cell
// on a produce line, whose request reads the same vacant line.
func spokenForFixtureAs(t *testing.T, occupied bool, role protocol.ClaimRole) (*Engine, *store.DB, int64) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)

	procID, err := db.CreateProcess("W1-PROC", "double-supply race", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: "ALN_004", Code: "A04", Name: "ALN_004", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := db.CreateStyle("W1-STYLE", "", procID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(procID, &styleID), "set active style")

	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "ALN_004", Role: role,
		SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "BRKT",
		UOPCapacity: 40, ReorderPoint: 25, AutoReorder: domain.Ptr(true),
		InboundSource: "SYN_MARKET", OutboundDestination: "SYN_MARKET",
		InboundStaging: "SLN_005", OutboundStaging: "SLN_006",
	})
	testutil.MustNoErr(t, err, "upsert claim")

	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	// remaining=13, under the reorder point of 25 — the cell wants material.
	// active_bin_id is bin 24, exactly as Core's 05:51:50 bind left it; the
	// runtime ORDER pointers stay nil, which is the state under test.
	bin := int64(24)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 13), "seed runtime")

	bridgeCore(t, eng, headOccupancyStub(t, occupied).URL)
	holdPlaces(t, eng, everyAs(occupied))
	return eng, db, nodeID
}

// headOccupancyStub answers Core's node-bins telemetry with one fixed verdict
// for every node asked about. `false` is Core being honest during the
// pickup→delivery gap: the carrier really is in the robot's hands.
func headOccupancyStub(t *testing.T, occupied bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := []map[string]any{}
		if r.URL.Path == "/api/telemetry/node-bins" {
			for _, n := range strings.Split(r.URL.Query().Get("nodes"), ",") {
				if n == "" {
					continue
				}
				rows = append(rows, map[string]any{"node_name": n, "occupied": occupied})
			}
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// seedInFlightSwap creates the swap order the way a single_robot cycle leaves it
// in the Edge DB at the moment of the race.
//
// delivery_node is the SUPERMARKET, not the cell, and that is not a shortcut in
// the fixture: a single_robot swap is ONE complex order carrying the new carrier
// in and the old one out, so the order's delivery node is where the OLD carrier
// ends up and the new one lands at the cell as an intermediate dropoff. It is
// why a delivery-node lookup cannot see this order coming, and why the guard
// asks process_node_id instead.
func seedInFlightSwap(t *testing.T, db *store.DB, nodeID int64) int64 {
	t.Helper()
	orderID, err := db.CreateOrder("w1-swap-in-flight", orders.TypeComplex,
		&nodeID, false, 1, "SYN_MARKET", "", "", protocol.Height{}, true, "BRKT", "", "")
	testutil.MustNoErr(t, err, "create in-flight swap order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(orders.StatusInTransit)), "set in_transit")
	return orderID
}

func countOrders(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow("SELECT COUNT(*) FROM orders").Scan(&n), "count orders")
	return n
}

// TestConsumeDowngrade_RefusesWhileTheSwapIsStillInFlight is the race case.
//
// RED before the docker suites were carried onto the two verdict signatures:
// the request is ACCEPTED and mints a second plain move
// SYN_MARKET → ALN_004 — order 137 in the run above, the one that never moved
// again.
func TestConsumeDowngrade_RefusesWhileTheSwapIsStillInFlight(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, false)
	swapID := seedInFlightSwap(t, db, nodeID)

	// The pickup has already fired, so the cell's runtime names nothing. Assert
	// that rather than assume it: the whole defect is that this state LOOKS idle
	// and is not, and a fixture that quietly left a pointer set would pass for
	// the wrong reason.
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if rt.ActiveOrderID != nil || rt.StagedOrderID != nil {
		t.Fatalf("fixture drifted: both runtime pointers must be nil at the moment of the race, got active=%v staged=%v",
			rt.ActiveOrderID, rt.StagedOrderID)
	}
	if ok, reason := eng.CanAcceptOrders(nodeID); !ok {
		t.Fatalf("fixture drifted: CanAcceptOrders said %q, but at 05:51:52 it said true — that is why the tick fired", reason)
	}

	before := countOrders(t, db)
	res, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder)
	if err == nil {
		minted := "nothing"
		if res != nil && res.Order != nil {
			minted = fmt.Sprintf("order %d (%s %s→%s)", res.Order.ID, res.Order.OrderType,
				res.Order.SourceNode, res.Order.DeliveryNode)
		}
		t.Fatalf("request ACCEPTED while swap %d is in flight; it minted %s — this is the double-supply race",
			swapID, minted)
	}
	if !strings.Contains(err.Error(), "already on its way") {
		t.Errorf("refusal = %q, want the sentence that says a bin is already coming", err)
	}
	if !strings.Contains(err.Error(), "still working this position") {
		t.Errorf("refusal = %q, want it to name the in-flight order", err)
	}
	if after := countOrders(t, db); after != before {
		t.Errorf("order count %d → %d: a second delivery was minted into a position a robot is already filling",
			before, after)
	}
}

// TestConsumeDowngrade_MintsOnceTheSwapCompletes is the escape case, and it is
// the half that proves replenishment was not simply switched off. Same cell,
// same threshold; the only difference is that the swap has landed.
func TestConsumeDowngrade_MintsOnceTheSwapCompletes(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, true)
	swapID := seedInFlightSwap(t, db, nodeID)
	testutil.MustNoErr(t, db.UpdateOrderStatus(swapID, string(orders.StatusConfirmed)), "complete the swap")

	before := countOrders(t, db)
	if _, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder); err != nil {
		t.Fatalf("request refused after the swap completed: %v — the cell can no longer be resupplied", err)
	}
	if after := countOrders(t, db); after <= before {
		t.Errorf("order count %d → %d: nothing was minted for a cell below its reorder point", before, after)
	}
}

// TestConsumeDowngrade_StillDowngradesWhenTheNodeIsTrulyBare keeps the downgrade
// honest. A person pulled the carrier off by hand and nothing is on its way:
// Core's "empty" and "this position is bare" agree, which is the case the
// downgrade was written for. It must still fire, and the log line that announces
// it must still be true when it does.
func TestConsumeDowngrade_StillDowngradesWhenTheNodeIsTrulyBare(t *testing.T) {
	t.Parallel()
	eng, _, nodeID := spokenForFixture(t, false)

	res, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerOperator)
	if err != nil {
		t.Fatalf("bare position refused: %v — the guard is blocking the case the downgrade exists for", err)
	}
	if res == nil || res.Order == nil {
		t.Fatalf("no simple delivery minted for a bare position: %+v", res)
	}
	if res.Order.OrderType != orders.TypeMove {
		t.Errorf("order type = %q, want a plain move (the downgrade)", res.Order.OrderType)
	}
	if res.Order.SourceNode != "SYN_MARKET" || res.Order.DeliveryNode != "ALN_004" {
		t.Errorf("downgrade endpoints = %q→%q, want SYN_MARKET→ALN_004",
			res.Order.SourceNode, res.Order.DeliveryNode)
	}
}

// TestConsumeDowngrade_OnlyOnAnActableEmptyRow: the REQUEST reads its line
// from the bins table (site 11 of the reads), and only a row that may be
// decided from and says the line is empty downgrades the swap. A table that
// may not be decided from, a line the table holds no row for, and a name Core
// has no node for all read occupied — the suppressing answer — so the request
// builds the swap, as it did when Core could not be read.
func TestConsumeDowngrade_OnlyOnAnActableEmptyRow(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		hold func(eng *Engine)
	}{
		{"the table may not be decided from", func(eng *Engine) {
			eng.feeds.now = func() time.Time { return time.Now().Add(ActableAckWithin + time.Second) }
		}},
		{"the table holds no row for the line", func(eng *Engine) {
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: "SLN_005"}, protocol.NodeBinsRow{Node: "SLN_006"})
		}},
		{"Core has no node by the line's name", func(eng *Engine) {
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: "ALN_004", State: protocol.BinsStateUnknown},
				protocol.NodeBinsRow{Node: "SLN_005"}, protocol.NodeBinsRow{Node: "SLN_006"})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, nodeID := spokenForFixture(t, false)
			coreNeverAnswers(t, eng)
			c.hold(eng)
			res, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerOperator)
			testutil.MustNoErr(t, err, "request")
			if res == nil || res.Order == nil || res.Order.OrderType == orders.TypeMove {
				t.Errorf("result %+v: want the swap, not the downgrade to a plain move", res)
			}
		})
	}
}

// bareLineGate is everything a request asks of a bare line before it sends
// the bin: the runtime slots and every live order bound for the line
// (guardLineRequest), then the line's own rows (gateLineRows).
func bareLineGate(eng *Engine, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) error {
	if _, err := eng.guardLineRequest(node, runtime, claim); err != nil {
		return err
	}
	return eng.gateLineRows(node, claim, true)
}

// TestConsumeDowngrade_LoaderWindowIsExempt pins the exemption. A manual_swap
// window runs a multi-order queue on purpose — CanAcceptOrders returns true for
// one while its own orders are in flight — so holding it to one bin at a time
// would stall the empties it exists to supply. The same exemption
// guardStyleTransition and guardCatidMismatch carry.
func TestConsumeDowngrade_LoaderWindowIsExempt(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, false)
	seedInFlightSwap(t, db, nodeID)

	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")
	runtime, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	claim := requestedClaimAtNode(db, node)
	if claim == nil {
		t.Fatal("no active claim")
	}
	claim.SwapMode = protocol.SwapModeManualSwap

	if err := bareLineGate(eng, node, runtime, claim); err != nil {
		t.Errorf("loader window refused: %v — manual_swap must stay exempt", err)
	}
}

// ── THE REGRESSION: W1'S WITNESS GOES BLIND WHEN THE LEG DEPARTS ──────────
//
// Every case above leaves the in-flight leg VISIBLE to orderWorksTheCell, so
// the guard's row arm always had a row to refuse on. Production's window does
// not look like that. 0cc734c3 (2026-09-03) rewrote that arm to filter its rows
// through orderWorksTheCell, and single_robot's step-8 pickup at OutboundStaging
// stamps the leg DEPARTED while its own step-7 placement is still unrecorded —
// so the witness row is filtered away at exactly the instant it is needed.
//
// The reason this file could not see it: seedInFlightSwap creates a STEPLESS
// order (CreateOrder, no steps_json), and the departure machinery reads
// steps_json. A stepless row can never depart, so no case here could ever
// produce the state the plant runs into. The fix is not defeated by a wrong
// guard; it is defeated by an input the test never produced.

// mkDepartedSinglePlacer seeds the production state at the instant of the race:
// a REAL single_robot leg (steps from the shipping builder), driven through the
// REAL pickup handler at OutboundStaging, on a cell whose runtime holds no bin.
//
// It differs from seedInFlightSwap in the four ways that matter:
//
//  1. real steps via BuildSingleSwapSteps — the departure machinery reads
//     steps_json, and a stepless row cannot depart;
//  2. the departure is driven by eng.HandleBinPickedUp, not by MarkOrderDeparted
//     — so the case covers the STAMPING RULE as well as the guard, and a future
//     fix that moves the stamp cannot pass it by accident;
//  3. active_bin_id is CLEARED and asserted nil — that is what the step-4 press
//     pickup did, and it is the state the whole defect lives in. spokenForFixture
//     seeds bin 24 there; left set, the case would pass for the wrong reason;
//  4. the runtime ORDER pointers stay nil, so the durable-row arm is the only
//     witness left. TestSingleRobotWindow_… pins the slot arm; this pins the row
//     arm, which is the one 0cc734c3 blinded.
func mkDepartedSinglePlacer(t *testing.T, eng *Engine, db *store.DB, nodeID int64) *storeorders.Order {
	t.Helper()
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "get node")
	claim := requestedClaimAtNode(db, node)
	if claim == nil {
		t.Fatal("no active claim — the fixture seeds one")
	}
	steps := BuildSingleSwapSteps(claim)
	if len(steps) == 0 {
		t.Fatal("BuildSingleSwapSteps produced nothing — the claim is missing a staging node")
	}
	leg := mkSwapLeg(t, db, nodeID, "w1-departed-single", steps, "SYN_MARKET")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(orders.StatusInTransit)), "set in_transit")

	// Step 4 already happened: the robot lifted the old carrier off the line and
	// the runtime lost its bin. Assert it rather than assume it.
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, nil), "clear active bin")
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if rt.ActiveBinID != nil {
		t.Fatalf("fixture drift: active_bin_id = %v, want nil — the press pickup cleared it, and the "+
			"unrecorded-placement window is exactly the interval where it is nil", *rt.ActiveBinID)
	}

	// Step 8: the outbound-staging pickup, through the real handler.
	eng.HandleBinPickedUp(leg.UUID, 0, claim.OutboundStaging)

	after, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "re-read leg")
	if protocol.IsTerminal(after.Status) {
		t.Fatal("fixture drift: the leg must still be non-terminal — a terminal leg is filtered by the " +
			"query itself and would prove nothing about the departure filter")
	}
	return after
}

// TestConsumeDowngrade_RefusesWhileTheDepartedSwapHasNotPlacedYet is the
// regression case, and the one the whole design exists for.
//
// The leg has left the cell's nodes but its own step-7 placement at ALN_004 has
// not been recorded anywhere the Edge can see — active_bin_id is nil and Core's
// telemetry honestly answers "empty", because the carrier is in the robot's
// hands. The cell therefore LOOKS bare to every surface that asks a position
// question, and the only thing that knows better is the order row.
//
// RED at the unfixed tree on the file's own failure line: the leg is stamped
// departed at step 8, orderWorksTheCell filters it out of the guard's row scan,
// and the downgrade mints a second bare move SYN_MARKET→ALN_004 into a position
// the leg that just "departed" is about to fill.
func TestConsumeDowngrade_RefusesWhileTheDepartedSwapHasNotPlacedYet(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, false)
	leg := mkDepartedSinglePlacer(t, eng, db, nodeID)

	before := countOrders(t, db)
	res, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder)
	if err == nil {
		minted := "nothing"
		if res != nil && res.Order != nil {
			minted = fmt.Sprintf("order %d (%s %s→%s)", res.Order.ID, res.Order.OrderType,
				res.Order.SourceNode, res.Order.DeliveryNode)
		}
		t.Fatalf("request ACCEPTED while swap %d is in flight; it minted %s — this is the double-supply race",
			leg.ID, minted)
	}
	if !strings.Contains(err.Error(), "already on its way") {
		t.Errorf("refusal = %q, want the sentence that says a bin is already coming", err)
	}
	if after := countOrders(t, db); after != before {
		t.Errorf("order count %d → %d: a second delivery was minted into a position a robot is already filling",
			before, after)
	}
}

// TestConsumeDowngrade_MintsOncePlacementIsRecorded is the escape, and without it
// the fix above is just replenishment switched off for single_robot.
//
// Same cell, same departed leg, same threshold. The only difference is that
// Core's intermediate dropoff has landed, so the Edge has a carrier bound at the
// cell and the leg's departure completes from that second trigger. The row stops
// being a witness because it has stopped being true, not because a rule stopped
// asking — and the next request goes through.
func TestConsumeDowngrade_MintsOncePlacementIsRecorded(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, false)
	leg := mkDepartedSinglePlacer(t, eng, db, nodeID)
	if leg.Departed {
		t.Fatal("fixture drift: the leg departed with its placement unrecorded — the case above is what " +
			"stops that, and this one has nothing left to escape from")
	}

	// The step-7 record, through the real handler: Core moved the fresh carrier
	// onto the cell and says so.
	eng.HandleBinLanded(protocol.BinLanded{
		BinID:        placedBinID,
		CoreNodeName: "ALN_004",
		Count:        40,
		Epoch:        1,
		PlacedSeq:    testPlacedSeq.Add(1),
	})

	after, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "re-read leg")
	if !after.Departed {
		t.Fatal("the placement was recorded and the leg still has not departed — this cell is now shut " +
			"until the leg reaches the supermarket and a person confirms it")
	}
	if protocol.IsTerminal(after.Status) {
		t.Fatal("fixture drift: the leg must still be non-terminal, or the reopen is just terminal arriving")
	}

	before := countOrders(t, db)
	if _, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder); err != nil {
		t.Fatalf("request refused after the placement was recorded: %v — the cell can no longer be resupplied", err)
	}
	if got := countOrders(t, db); got <= before {
		t.Errorf("order count %d → %d: nothing was minted for a cell below its reorder point", before, got)
	}
}

// ── W1'S LEFTOVER: A CART LANDED IN THE SAME SECOND AS THE RE-REQUEST ─────
//
// The sim's WELD-1 (round 4, Core order 271): a swap's supply landed a part-full
// carrier at the cell, the sweep asked in the same second, and Core's occupancy,
// a moment behind the landing this Edge had already bound, read the cell empty:
// the swap was downgraded to a plain move onto the carrier, which never moved
// again. The Edge's own record of the landing now holds the cell occupied for
// landingSettle (heldByItsOwnLanding).

// newOrdersSince is the type and delivery of each order created after the first n.
func newOrdersSince(t *testing.T, db *store.DB, n int) []string {
	t.Helper()
	rows, err := db.DB.Query(`SELECT order_type, COALESCE(delivery_node, '') FROM orders ORDER BY id`)
	testutil.MustNoErr(t, err, "list orders")
	defer rows.Close()
	var out []string
	for i := 0; rows.Next(); i++ {
		var typ, dest string
		testutil.MustNoErr(t, rows.Scan(&typ, &dest), "scan order")
		if i >= n {
			out = append(out, typ+" "+dest)
		}
	}
	return out
}

// TestConsumeDowngrade_ACartLandedThisSecondKeepsTheSwap: Core reads the cell
// empty, this Edge recorded a landing there this second: the request keeps the
// swap and mints no plain move onto the cell. A landing records Core's part
// (landing), its order's part (delivery) or the claim's part assumed (decision
// 57), and each is a landing this second.
//
// RED at edb48c1e: the request mints a move SYN_MARKET → ALN_004. RED for
// delivery and assumed until the settle read every source a landing records.
func TestConsumeDowngrade_ACartLandedThisSecondKeepsTheSwap(t *testing.T) {
	t.Parallel()
	for _, src := range []string{string(domain.CarrierFromLanding), string(domain.CarrierFromDelivery), "assumed"} {
		t.Run(src, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID := spokenForFixture(t, false)
			testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "BRKT", src != "assumed", src),
				"the landing this Edge recorded")

			before := countOrders(t, db)
			if _, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder); err != nil {
				t.Fatalf("request refused: %v", err)
			}
			minted := newOrdersSince(t, db, before)
			swap := false
			for _, o := range minted {
				if o == string(orders.TypeMove)+" ALN_004" {
					t.Errorf("minted a plain move onto the cell a carrier landed on this second (%v): the downgrade on Core's occupancy alone", minted)
				}
				if strings.HasPrefix(o, string(orders.TypeComplex)+" ") {
					swap = true
				}
			}
			if !swap {
				t.Errorf("minted %v, want the swap", minted)
			}
		})
	}
}

// TestProduceRequest_ACartLandedThisSecondKeepsTheSwap: the consume test above
// on a produce line. Its REQUEST reads the same vacant line (planVacantLine,
// for both roles), and so the same one answer to "is there a bin on this node"
// (binOnNode): Core reads the cell empty, this Edge recorded a landing there this
// second, and the request keeps its swap and sends no plain empty onto the
// carrier that has just landed.
//
// RED at 9e83ae81: the produce request read Core's record alone and minted a
// plain empty onto the cell (retrieve ALN_004).
func TestProduceRequest_ACartLandedThisSecondKeepsTheSwap(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixtureAs(t, false, protocol.ClaimRoleProduce)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "", false, string(domain.CarrierFromLanding)),
		"the landing this Edge recorded")

	before := countOrders(t, db)
	if _, err := eng.RequestProduceSwap(nodeID, 0); err != nil {
		t.Fatalf("request refused: %v", err)
	}
	minted := newOrdersSince(t, db, before)
	swap := false
	for _, o := range minted {
		if !strings.HasPrefix(o, string(orders.TypeComplex)+" ") && strings.HasSuffix(o, " ALN_004") {
			t.Errorf("minted a plain empty onto the cell a carrier landed on this second (%v): the produce "+
				"request read Core's occupancy alone", minted)
		}
		if strings.HasPrefix(o, string(orders.TypeComplex)+" ") {
			swap = true
		}
	}
	if !swap {
		t.Errorf("minted %v, want the swap", minted)
	}
}

// TestProduceRequest_ALandingDoesNotLetASecondSwapPastTheInFlightOne: the
// consume test of that name on a produce line: the request kept from its plain
// empty by the landing still asks what is on its way (gateLineRows), and is
// refused while the swap is in flight.
func TestProduceRequest_ALandingDoesNotLetASecondSwapPastTheInFlightOne(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixtureAs(t, false, protocol.ClaimRoleProduce)
	seedInFlightSwap(t, db, nodeID)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "", false, string(domain.CarrierFromLanding)),
		"Core's re-arm, recorded as a landing")

	before := countOrders(t, db)
	if _, err := eng.RequestProduceSwap(nodeID, 0); err == nil {
		t.Fatalf("request accepted while the swap is in flight; minted %v", newOrdersSince(t, db, before))
	} else if !strings.Contains(err.Error(), "already on its way") {
		t.Errorf("refusal = %q, want the sentence that says a bin is already coming", err)
	}
}

// TestConsumeDowngrade_AnEmptyCellStillDowngrades: Core reads the cell empty and
// this Edge's last record there is a departure: the plain delivery, as before.
func TestConsumeDowngrade_AnEmptyCellStillDowngrades(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, false)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "", false, string(domain.CarrierDeparted)),
		"the carrier left")

	before := countOrders(t, db)
	if _, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder); err != nil {
		t.Fatalf("request refused: %v", err)
	}
	if minted := newOrdersSince(t, db, before); len(minted) != 1 || minted[0] != string(orders.TypeMove)+" ALN_004" {
		t.Errorf("minted %v, want one plain move onto the empty cell", minted)
	}
}

// TestConsumeDowngrade_ALandingPastItsSettleDoesNotOutrankCore: a landing this
// Edge recorded longer ago than landingSettle no longer holds the cell against
// Core (a carrier moved off by hand in Core shows the Edge no departure).
func TestConsumeDowngrade_ALandingPastItsSettleDoesNotOutrankCore(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, false)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "BRKT", true, string(domain.CarrierFromLanding)),
		"the landing")
	_, err := db.DB.Exec(`UPDATE process_node_runtime_states SET lineside_at = datetime('now', '-120 seconds') WHERE process_node_id = ?`, nodeID)
	testutil.MustNoErr(t, err, "two minutes ago")

	before := countOrders(t, db)
	if _, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder); err != nil {
		t.Fatalf("request refused: %v", err)
	}
	if minted := newOrdersSince(t, db, before); len(minted) != 1 || minted[0] != string(orders.TypeMove)+" ALN_004" {
		t.Errorf("minted %v, want the plain move: a landing two minutes old does not outrank Core", minted)
	}
}

// TestConsumeDowngrade_ALandingDoesNotLetASecondSwapPastTheInFlightOne: W1's own
// state with a fresh landing record (Core's re-arm of a swap's intermediate drop
// lands too): the request kept from its downgrade still asks what is on its way,
// and is refused while the swap is in flight.
func TestConsumeDowngrade_ALandingDoesNotLetASecondSwapPastTheInFlightOne(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, false)
	seedInFlightSwap(t, db, nodeID)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "BRKT", true, string(domain.CarrierFromLanding)),
		"Core's re-arm, recorded as a landing")

	before := countOrders(t, db)
	if _, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder); err == nil {
		t.Fatalf("request accepted while the swap is in flight; minted %v", newOrdersSince(t, db, before))
	} else if !strings.Contains(err.Error(), "already on its way") {
		t.Errorf("refusal = %q, want the sentence that says a bin is already coming", err)
	}
}

// TestBinOnNode_IsTheRequestsAnswer (brief M, M6.2; the owner's ruling
// 2026-11-28): "is there a bin on this node" has one answer (binOnNode), and
// every START asker reads REQUEST's. REQUEST's is its own composition over its
// own reads, one composition for both roles (requestOccupancy): Core's record of
// the cell (claimOccupancy, occupancyKnownNodesOnly) and the landing guard over
// the runtime row it holds (heldByItsOwnLanding), read as planVacantLine reads
// the head (isOccupied). START's is each asker's
// reading of the node through the plan's node state (nodeStateAt). Every case
// of Core's record (no bin, a bin, no row, a copy that may not be decided from,
// a name Core's node list does not know) against every case of this Edge's
// record (nothing bound, the carrier departed, a landing just now, one past its
// settle, a bin bound by no landing, no runtime row) gives one answer.
func TestBinOnNode_IsTheRequestsAnswer(t *testing.T) {
	t.Parallel()
	for _, rec := range binRecords {
		t.Run(rec.name, func(t *testing.T) {
			t.Parallel()
			eng, db, processID, node := binOnNodeFixture(t, rec)
			claim := &processes.NodeClaim{CoreNodeName: "N", Role: protocol.ClaimRoleConsume,
				SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "OLD"}
			for _, rc := range binRuntimes {
				rc.seed(t, db, node.ID)
				rt, err := db.GetProcessNodeRuntime(node.ID)
				if err != nil {
					rt = nil
				}
				held, _ := eng.requestOccupancy(node, rt, claim, eng.claimOccupancy(claim))
				request := isOccupied(held, "N")
				for _, a := range binAskers {
					if a.boundOnly && (rt == nil || rt.ActiveBinID == nil) || a.answeredOnly && !rec.answers {
						continue
					}
					if start := a.bin(t, eng, processID); start != request {
						t.Errorf("%s, %s: %s reads a bin %v, REQUEST %v", rec.name, rc.name, a.name, start, request)
					}
				}
			}
		})
	}
}

// binAsker is one START asker of "is there a bin on this node", asked of N
// through the plan's node state (nodeStateAt), as START asks it. boundOnly
// marks an asker that asks only where the seat binds a carrier whose part it
// records (the done rule: the part on the line is the Edge's to know).
// answeredOnly marks the one asker that reads "cannot answer" as it read it
// before, not as a bin (a position only the entering style uses: the owner's
// answer 3b, pinned by TestPressPositions_ANewPositionReadsCoresRecord).
type binAsker struct {
	name         string
	bin          func(t *testing.T, eng *Engine, processID int64) bool
	boundOnly    bool
	answeredOnly bool
}

var binAskers = []binAsker{
	{name: "START's node state", bin: func(t *testing.T, eng *Engine, processID int64) bool {
		return !eng.nodeStateAt(processID)("N").Empty
	}},
	{name: "the empty rule", bin: func(t *testing.T, eng *Engine, processID int64) bool {
		from := &processes.NodeClaim{CoreNodeName: "N", PayloadCode: "OLD"}
		to := &processes.NodeClaim{CoreNodeName: "N", PayloadCode: "NEW"}
		d := ApplyNodeState([]ChangeoverNodeDiff{{CoreNodeName: "N", Situation: SituationSwap, FromClaim: from, ToClaim: to}},
			eng.nodeStateAt(processID))
		return d[0].Situation == SituationSwap // empty: the refill only (Add)
	}},
	{name: "the press's vacancy split", bin: func(t *testing.T, eng *Engine, processID int64) bool {
		from, to := pressClaim("N", "N_B", "OLD"), pressClaim("N", "N_B", "NEW")
		d := ChangeoverNodeDiff{CoreNodeName: "N", Situation: SituationSwap, FromClaim: &from, ToClaim: &to}
		// N_B is no node of the process: unsure, so a bin, and the split is N's.
		return !pressHasVacantPosition(d, eng.nodeStateAt(processID))
	}},
	{name: "rule 12's reading of a leaving position", bin: func(t *testing.T, eng *Engine, processID int64) bool {
		from := []processes.NodeClaim{{CoreNodeName: "N", PayloadCode: "OLD"}}
		to := []processes.NodeClaim{{CoreNodeName: "M", PayloadCode: "NEW"}}
		return placesFor(from, to, domain.CoreNodeKinds{}).withLine(from, to, eng.nodeStateAt(processID)).leaving["N"]
	}},
	{name: "rule 12's reading of an entering position", bin: func(t *testing.T, eng *Engine, processID int64) bool {
		from := []processes.NodeClaim{{CoreNodeName: "M", PayloadCode: "OLD"}}
		to := []processes.NodeClaim{{CoreNodeName: "N", PayloadCode: "NEW"}}
		return placesFor(from, to, domain.CoreNodeKinds{}).withLine(from, to, eng.nodeStateAt(processID)).standing["N"]
	}},
	{name: "START's lift-ahead gate", bin: func(t *testing.T, eng *Engine, processID int64) bool {
		ahead, _ := eng.orderLiftAheadAt(releasedLiftAtN(t, eng, processID), []string{"N"}, eng.binAt(processID))
		return ahead == liftLeaving // released towards its lift at N, and the bin is still there
	}},
	{name: "the done rule", boundOnly: true, bin: func(t *testing.T, eng *Engine, processID int64) bool {
		// A one-position consume Add whose seat records the entering part (NEW):
		// done, Unchanged, only with that bin there.
		to := &processes.NodeClaim{CoreNodeName: "N", Role: protocol.ClaimRoleConsume, PayloadCode: "NEW"}
		d := ApplyNodeState([]ChangeoverNodeDiff{{CoreNodeName: "N", Situation: SituationAdd, ToClaim: to}},
			eng.nodeStateAt(processID))
		return d[0].AlreadyDone
	}},
	{name: "the entering press's own front", answeredOnly: true, bin: func(t *testing.T, eng *Engine, processID int64) bool {
		return enteringOnlyPlan(t, eng.nodeStateAt(processID), "N", "N_B")["N"] == SituationSwap
	}},
	{name: "the entering press's back", answeredOnly: true, bin: func(t *testing.T, eng *Engine, processID int64) bool {
		return enteringOnlyPlan(t, eng.nodeStateAt(processID), "M", "N")["N"] == SituationSwap
	}},
}

// enteringOnlyPlan is the press positions' plan of an entering Index press on
// front and back that no leaving claim stands on (PlanPressPositions): each
// position's situation, the swap when a bin is there, else the delivery (Add).
func enteringOnlyPlan(t *testing.T, state func(string) NodeState, front, back string) map[string]ChangeoverSituation {
	t.Helper()
	to := pressClaim(front, back, "NEW")
	out := map[string]ChangeoverSituation{}
	for _, d := range PlanPressPositions([]ChangeoverNodeDiff{{CoreNodeName: front, Situation: SituationAdd, ToClaim: &to}}, nil, state) {
		out[d.CoreNodeName] = d.Situation
	}
	if len(out) != 2 {
		t.Fatalf("the entering press on %s, %s planned %v, want both positions", front, back, out)
	}
	return out
}

// releasedLiftAtN is an order that only lifts N's bin, released past its wait
// towards the lift (seedLiftOnlyAt, releaseFromItsWait), made once per engine.
func releasedLiftAtN(t *testing.T, eng *Engine, processID int64) *storeorders.Order {
	t.Helper()
	if o, err := eng.db.GetOrderByUUID("uuid-bin-lift"); err == nil && o != nil {
		return o
	}
	nodes, err := eng.db.ListProcessNodesByProcess(processID)
	testutil.MustNoErr(t, err, "list nodes")
	id := seedLiftOnlyAt(t, eng.db, findNodeByCoreName(nodes, "N").ID, "N", "uuid-bin-lift", orders.StatusPending)
	releaseFromItsWait(t, eng.db, id)
	o, err := eng.db.GetOrder(id)
	testutil.MustNoErr(t, err, "read the lift")
	return o
}

// binRecord is a case of Core's bins record at N.
type binRecord struct {
	name string
	// rows is the bins copy pushed (nil: none, the copy not to be decided from).
	rows []protocol.NodeBinsRow
	// nodes is Core's node list (nil: none held, the check skipped).
	nodes []protocol.NodeInfo
	// answers is whether the Edge's copy answers for N (binOnNode's bin or no
	// bin, not its "cannot answer").
	answers bool
}

var binRecords = []binRecord{
	{"Core: no bin", []protocol.NodeBinsRow{{Node: "N"}}, nil, true},
	{"Core: a bin", []protocol.NodeBinsRow{{Node: "N", Occupied: true}}, nil, true},
	{"Core: no row", []protocol.NodeBinsRow{{Node: "OTHER"}}, nil, false},
	{"Core: not current", nil, nil, false},
	{"Core: a name it does not know", []protocol.NodeBinsRow{{Node: "N"}}, []protocol.NodeInfo{{Name: "OTHER"}}, false},
}

// binRuntime is a case of this Edge's runtime row at N.
type binRuntime struct {
	name string
	seed func(t *testing.T, db *store.DB, nodeID int64)
}

var binRuntimes = []binRuntime{
	{"nothing bound", func(t *testing.T, db *store.DB, nodeID int64) { binSeat(t, db, nodeID, nil, "", 0) }},
	{"the carrier departed", func(t *testing.T, db *store.DB, nodeID int64) {
		binSeat(t, db, nodeID, nil, string(domain.CarrierDeparted), 0)
	}},
	{"landed just now", func(t *testing.T, db *store.DB, nodeID int64) {
		binSeat(t, db, nodeID, domain.Ptr(int64(7)), string(domain.CarrierFromLanding), 0)
	}},
	{"landed an hour ago", func(t *testing.T, db *store.DB, nodeID int64) {
		binSeat(t, db, nodeID, domain.Ptr(int64(7)), string(domain.CarrierFromLanding), 3600)
	}},
	{"bound, no landing", func(t *testing.T, db *store.DB, nodeID int64) { binSeat(t, db, nodeID, domain.Ptr(int64(7)), "", 0) }},
	{"no runtime row", func(t *testing.T, db *store.DB, nodeID int64) {
		_, err := db.DB.Exec(`DELETE FROM process_node_runtime_states WHERE process_node_id = ?`, nodeID)
		testutil.MustNoErr(t, err, "delete the runtime row")
	}},
}

// binSeat writes N's runtime row: the bin bound (nil: none), the lineside
// source, and its stamp ago seconds ago, with the entering part recorded.
func binSeat(t *testing.T, db *store.DB, nodeID int64, bin *int64, src string, ago int) {
	t.Helper()
	_, err := db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	_, err = db.DB.Exec(`UPDATE process_node_runtime_states SET active_bin_id = ?, lineside_payload_code = 'NEW',
		lineside_payload_known = 1, lineside_source = ?, lineside_at = datetime('now', ?) WHERE process_node_id = ?`,
		bin, src, fmt.Sprintf("-%d seconds", ago), nodeID)
	testutil.MustNoErr(t, err, "seat N")
}

// binOnNodeFixture is one process with one node, N, and Core's record as rec
// gives it.
func binOnNodeFixture(t *testing.T, rec binRecord) (*Engine, *store.DB, int64, *processes.Node) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, err := db.CreateProcess("BIN-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "N", Code: "N", Name: "N", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read node")
	if rec.nodes != nil {
		eng.SetCoreNodes(rec.nodes, false)
	}
	if rec.rows != nil {
		eng.binWatchSource = eng.stationService.WatchedBinNodes
		testutil.MustNoErr(t, pushBins(eng, rec.rows...), "Core's record")
	}
	return eng, db, processID, node
}
