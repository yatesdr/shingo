package engine

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// What a REQUEST asks of its line before it sends the swap (guardLineRequest),
// and that it reads nothing else: never the bins copy, to choose what it sends.
//
// ── THE DOUBLE-SUPPLY RACE ────────────────────────────────────────────────
//
// The cases reproduce one line in the seconds a single_robot swap is between
// its pickup and its delivery, both runtime order pointers empty:
//
//	05:51:45  bin_picked_up: bin=24 at=ALN_004         the swap lifts the old carrier
//	05:51:46  autoreorder eval: gate=no_bin_bound      ticks held, evaluator asleep
//	05:51:50  uop_adjustment: bound bin 24 to ALN_004  Core's intermediate dropoff re-arms it
//	05:51:52  autoreorder eval: remaining=13 canAccept=true reason=
//	05:51:52  a second order brings another bin to ALN_004
//	05:51:54  the in-flight swap sets ITS OWN bin down at ALN_004
//	05:51:56  order 137 HOLDING at ALN_004 — cannot place onto an occupied position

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
	testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, &bin, 13), "seed runtime")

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

// TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown: while an order of the
// line has still to set a bin down there, a request of either role is refused
// and makes nothing, whatever the bins copy says of the line.
//
// Scar: on the sim a consume line asked for material in the seconds between a
// swap's lift and its set-down; the line read free, and a second bin was sent to
// it, whose robot arrived at a full position and pinned the line's slot, locking
// machine, robot and bin until a person stepped in.
func TestRequest_RefusedWhileTheSwapHasStillToSetItsBinDown(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, occupied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/the copy reads a bin %v", role, occupied), func(t *testing.T) {
				t.Parallel()
				eng, db, nodeID := spokenForFixtureAs(t, occupied, role)
				seedInFlightSwap(t, db, nodeID)

				// The lift has already fired, so the line's runtime names nothing: the
				// state looks idle and is not.
				rt, err := db.GetProcessNodeRuntime(nodeID)
				testutil.MustNoErr(t, err, "read runtime")
				if rt.ActiveOrderID != nil || rt.StagedOrderID != nil {
					t.Fatalf("fixture: both runtime pointers must be nil, got active=%v staged=%v", rt.ActiveOrderID, rt.StagedOrderID)
				}
				if ok, reason := eng.CanAcceptOrders(nodeID); !ok {
					t.Fatalf("fixture: CanAcceptOrders said %q, so the request would never be made", reason)
				}
				assertRequestRefusedAsComing(t, eng, db, nodeID, role)
			})
		}
	}
}

// The gate fails closed: with the line's order rows unreadable it cannot tell
// whether a bin is on its way, so it refuses.
func TestRequest_RefusedWhileTheLinesOrdersCannotBeRead(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, true)
	node, _, claim, err := loadActiveNode(db, nodeID)
	testutil.MustNoErr(t, err, "load the line")
	testutil.MustNoErr(t, eng.binComing(node, claim), "the gate with nothing on its way")

	_, err = db.DB.Exec(`ALTER TABLE orders RENAME TO orders_hidden`)
	testutil.MustNoErr(t, err, "hide the orders")
	if err := eng.binComing(node, claim); err == nil {
		t.Error("the gate let the request through without reading the line's orders")
	}
}

// assertRequestRefusedAsComing presses the role's REQUEST and says it was
// refused with the sentence that a bin is on its way, and made nothing.
func assertRequestRefusedAsComing(t *testing.T, eng *Engine, db *store.DB, nodeID int64, role protocol.ClaimRole) {
	t.Helper()
	before := countOrders(t, db)
	var err error
	if role == protocol.ClaimRoleProduce {
		_, err = eng.RequestProduceSwap(nodeID, 0)
	} else {
		_, err = eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerAutoreorder)
	}
	if err == nil {
		t.Fatalf("the request was taken with a bin still to be set down on the line; it made %v", newOrdersSince(t, db, before))
	}
	if !strings.Contains(err.Error(), "is already bringing a bin to ALN_004") {
		t.Errorf("refusal = %q, want it to name the order bringing the line a bin", err)
	}
	if got := newOrdersSince(t, db, before); len(got) != 0 {
		t.Errorf("a refused request made %v", got)
	}
}

// TestRequest_GoesOnceTheSwapCompletes is the escape case, and it is
// the half that proves replenishment was not simply switched off. Same cell,
// same threshold; the only difference is that the swap has landed.
func TestRequest_GoesOnceTheSwapCompletes(t *testing.T) {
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

// TestRequest_ALegThatOnlyTakesAwayRefusesNothing: an order of the line that
// sets nothing down there brings it no bin, so a request goes past it.
func TestRequest_ALegThatOnlyTakesAwayRefusesNothing(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, true)
	leg := mkSwapLeg(t, db, nodeID, "takes-away", []protocol.ComplexOrderStep{
		buildStep("pickup", "ALN_004"), buildStep("dropoff", "SYN_MARKET")}, "SYN_MARKET")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(orders.StatusInTransit)), "in transit")

	before := countOrders(t, db)
	if _, err := eng.requestNodeMaterialFor(nodeID, 1, protocol.EpisodeTriggerOperator); err != nil {
		t.Fatalf("refused over an order that brings the line nothing: %v", err)
	}
	if got := newOrdersSince(t, db, before); len(got) != 1 {
		t.Errorf("the request made %v, want its one swap leg", got)
	}
}

// copySays is one answer of the bins copy for a line's own position.
type copySays struct {
	name string
	hold func(t *testing.T, eng *Engine, db *store.DB, nodeID int64)
}

// copyAnswers is every answer the bins copy can give for the line (ksLine),
// with the kept spot and a press's back reading as rows has them.
func copyAnswers(rows map[string]protocol.NodeBinInfo) []copySays {
	line := func(at protocol.NodeBinInfo) func(*testing.T, *Engine, *store.DB, int64) {
		return func(t *testing.T, eng *Engine, _ *store.DB, _ int64) {
			cell := maps.Clone(rows)
			cell[ksLine] = at
			readsAgain(t, eng, cell)
		}
	}
	return []copySays{
		{"a bin of the part", line(protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart})},
		{"another part's bin", line(protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OTHER"})},
		{"no bin", line(protocol.NodeBinInfo{})},
		{"no bin, one landed this second", func(t *testing.T, eng *Engine, db *store.DB, nodeID int64) {
			line(protocol.NodeBinInfo{})(t, eng, db, nodeID)
			testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, ksPart, true, string(domain.CarrierFromLanding)), "the landing")
		}},
		{"no copy since a restart", func(_ *testing.T, eng *Engine, _ *store.DB, _ int64) { forgetBins(eng) }},
		{"Core not answering", func(_ *testing.T, eng *Engine, _ *store.DB, _ int64) { coreSilent(eng) }},
	}
}

// TestRequest_SendsTheWholeSwapWhateverTheCopySays: for every swap type, both
// roles, with a kept spot and without, a REQUEST sends the same swap whatever
// the bins copy says of the line: a bin, none, a landing the copy has not caught
// up with, or nothing at all. What the floor has already done is Core's to leave
// out as it sends the robots. A press's back holds its right bin, so no chain
// goes ahead.
//
// Scar: the request chose between a swap and a plain delivery from the copy. A
// copy a moment behind sent a plain bin onto a full line, and one that could not
// answer after a restart held the request until it was dropped.
// cost: 16 leaves, each its own Edge and database: what is sent is read off the outbox, for every swap type
// and role, with a kept spot and without.
func TestRequest_SendsTheWholeSwapWhateverTheCopySays(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range protocol.ConfigurableSwapModes() {
			for _, kept := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/kept=%v", role, mode, kept), func(t *testing.T) {
					t.Parallel()
					rows := map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksPair: onDeckCarrier(role)}
					var want []string
					for _, says := range copyAnswers(rows) {
						eng, db, nodeID, _ := seedCell(t, role, mode, kept, rows)
						says.hold(t, eng, db, nodeID)
						door := doorMaterial
						if role == protocol.ClaimRoleProduce {
							door = doorProduce
						}
						testutil.MustNoErr(t, pressDoor(eng, nodeID, door), says.name)
						got := ordersSent(t, db, nodeID)
						if want == nil {
							want = got
							for _, o := range got {
								if !strings.HasPrefix(o, string(orders.TypeComplex)) {
									t.Errorf("the request sent %s, want only the swap's legs", o)
								}
							}
						}
						if !slices.Equal(got, want) {
							t.Errorf("the copy says %s: sent\n %v\nwant what a full line sends\n %v", says.name, got, want)
						}
					}
				})
			}
		}
	}
}

// ordersSent is the line's live orders as they were sent: type, source,
// delivery and steps, in the order they were made.
func ordersSent(t *testing.T, db *store.DB, nodeID int64) []string {
	t.Helper()
	rows, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the line's orders")
	slices.SortFunc(rows, func(a, b domain.Order) int { return cmp.Compare(a.ID, b.ID) })
	var out []string
	for _, o := range rows {
		steps, err := db.GetOrderStepsJSON(o.ID)
		testutil.MustNoErr(t, err, "steps")
		out = append(out, fmt.Sprintf("%s %s>%s %s", o.OrderType, o.SourceNode, o.DeliveryNode, steps))
	}
	return out
}

// TestRequest_LoaderWindowIsExempt pins the exemption. A manual_swap
// window runs a multi-order queue on purpose — CanAcceptOrders returns true for
// one while its own orders are in flight — so holding it to one bin at a time
// would stall the empties it exists to supply. The same exemption
// guardChangeover and guardCatidMismatch carry.
func TestRequest_LoaderWindowIsExempt(t *testing.T) {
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

	if err := eng.guardLineRequest(node, runtime, claim); err != nil {
		t.Errorf("loader window refused: %v — manual_swap must stay exempt", err)
	}
}

// ── THE DEPARTED LEG: W1'S WITNESS AFTER THE LEG LEAVES ───────────────────
//
// The guard's row arm filters its rows through orderWorksTheCell, and
// single_robot's step-8 pickup at OutboundStaging takes the leg off the cell's
// nodes while its own step-7 placement is still unrecorded: the row has to stay
// the witness through that instant. seedInFlightSwap's stepless order cannot
// depart, so the cases below seed a real leg (mkDepartedSinglePlacer).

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
//     witness left: the row arm's case, where
//     TestSingleRobotWindow_RefusedAt4_AdmittedAt8OnceThePlacementIsRecorded
//     holds the slot arm.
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
	testutil.MustNoErr(t, seatCart(db, nodeID, nil), "clear active bin")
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

// TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet: the leg has left the
// line's nodes and its step-7 set-down at ALN_004 is recorded nowhere the Edge
// can see (active_bin_id nil, the bin in the robot's hands), so only the order
// row knows better. The request is refused.
//
// Scar: the step-8 pickup stamped the leg departed, orderWorksTheCell filtered
// it out of the guard's row scan, and a second bin was sent into the position
// the leg was about to fill. No case could see it: seedInFlightSwap's stepless
// row never departs.
func TestRequest_RefusedWhileTheDepartedSwapHasNotPlacedYet(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := spokenForFixture(t, false)
	mkDepartedSinglePlacer(t, eng, db, nodeID)
	assertRequestRefusedAsComing(t, eng, db, nodeID, protocol.ClaimRoleConsume)
}

// TestRequest_GoesOncePlacementIsRecorded is the escape, and without it
// the fix above is just replenishment switched off for single_robot.
//
// Same cell, same departed leg, same threshold. The only difference is that
// Core's intermediate dropoff has landed, so the Edge has a carrier bound at the
// cell and the leg's departure completes from that second trigger. The row stops
// being a witness because it has stopped being true, not because a rule stopped
// asking — and the next request goes through.
func TestRequest_GoesOncePlacementIsRecorded(t *testing.T) {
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

// TestNodeStateAt_EmptyIsCoresRecord: a node's Empty is Core's record as the
// copy holds it, whatever this Edge's own row says; a copy that cannot answer
// reads no node empty. Rule 12 reads a bin there where either says one stands
// (withLine): a landing just now is ahead of the copy.
func TestNodeStateAt_EmptyIsCoresRecord(t *testing.T) {
	t.Parallel()
	from := []processes.NodeClaim{{CoreNodeName: "N", PayloadCode: "OLD"}}
	to := []processes.NodeClaim{{CoreNodeName: "M", PayloadCode: "NEW"}}
	for _, rec := range binRecords {
		t.Run(rec.name, func(t *testing.T) {
			t.Parallel()
			eng, db, processID, node := binRecordFixture(t, rec)
			for _, rc := range binRuntimes {
				rc.seed(t, db, node.ID)
				state := eng.nodeStateAt(processID)
				empty := rec.answers && !rec.rows[0].Occupied
				if got := state("N").Empty; got != empty {
					t.Errorf("%s, %s: Empty = %v, want %v", rec.name, rc.name, got, empty)
				}
				if got := placesFor(from, to, domain.CoreNodeKinds{}).withLine(from, to, state).leaving["N"]; got != (!empty || rc.bound) {
					t.Errorf("%s, %s: rule 12 reads a bin %v, want %v", rec.name, rc.name, got, !empty || rc.bound)
				}
			}
		})
	}
}

// binRecord is a case of Core's bins record at N.
type binRecord struct {
	name string
	// rows is the bins copy pushed (nil: none, the copy not to be decided from).
	rows []protocol.NodeBinsRow
	// nodes is Core's node list (nil: none held, the check skipped).
	nodes []protocol.NodeInfo
	// answers is whether the Edge's copy answers for N.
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
	name  string
	bound bool // the seat binds a bin
	seed  func(t *testing.T, db *store.DB, nodeID int64)
}

var binRuntimes = []binRuntime{
	{"nothing bound", false, func(t *testing.T, db *store.DB, nodeID int64) { binSeat(t, db, nodeID, nil, "", 0) }},
	{"the carrier departed", false, func(t *testing.T, db *store.DB, nodeID int64) {
		binSeat(t, db, nodeID, nil, string(domain.CarrierDeparted), 0)
	}},
	{"landed just now", true, func(t *testing.T, db *store.DB, nodeID int64) {
		binSeat(t, db, nodeID, domain.Ptr(int64(7)), string(domain.CarrierFromLanding), 0)
	}},
	{"landed an hour ago", true, func(t *testing.T, db *store.DB, nodeID int64) {
		binSeat(t, db, nodeID, domain.Ptr(int64(7)), string(domain.CarrierFromLanding), 3600)
	}},
	{"bound, no landing", true, func(t *testing.T, db *store.DB, nodeID int64) { binSeat(t, db, nodeID, domain.Ptr(int64(7)), "", 0) }},
	{"no runtime row", false, func(t *testing.T, db *store.DB, nodeID int64) {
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

// binRecordFixture is one process with one node, N, and Core's record as rec
// gives it.
func binRecordFixture(t *testing.T, rec binRecord) (*Engine, *store.DB, int64, *processes.Node) {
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
